"""s/disk-python: a storage component that keeps buckets in a folder of this server.

In the folder, `index.db` (SQLite) knows the buckets, objects and unfinished uploads, and `data/` holds the bytes in
files with random names. No name a client chose is ever part of a path, so "../x" is a key like any other. A write goes
into a new file first and becomes visible with one transaction in the index: a crash leaves the old object or the new
one, never half of one.
"""

import json
import os
import re
import secrets
import sqlite3
import time
from collections.abc import Iterable, Iterator
from contextlib import suppress
from hashlib import md5
from ipaddress import ip_address
from pathlib import Path
from threading import RLock
from typing import Any, BinaryIO, Literal, NamedTuple

from kild_component import Code, Component, ConnectError, Env, Info, Issue, Oneof, serve
from kild_component.gen.kild.component.v1.component_pb import Diagnostics, FieldError
from kild_component.gen.kild.storage.v1 import storage_pb as pb
from kild_component.gen.kild.storage.v1.storage_connect import StorageServiceSync

MIB = 1 << 20
SCHEMA = """
CREATE TABLE IF NOT EXISTS buckets(name TEXT PRIMARY KEY, created INTEGER NOT NULL, labels TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS objects(
  bucket TEXT NOT NULL REFERENCES buckets ON DELETE CASCADE, key BLOB NOT NULL, file TEXT NOT NULL, size INTEGER NOT NULL,
  etag TEXT NOT NULL, modified INTEGER NOT NULL, parts INTEGER NOT NULL, headers TEXT NOT NULL, PRIMARY KEY(bucket, key));
CREATE TABLE IF NOT EXISTS uploads(
  id TEXT PRIMARY KEY, bucket TEXT NOT NULL REFERENCES buckets ON DELETE CASCADE, key BLOB NOT NULL, started INTEGER NOT NULL,
  headers TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS parts(
  upload TEXT NOT NULL REFERENCES uploads ON DELETE CASCADE, number INTEGER NOT NULL, file TEXT NOT NULL, size INTEGER NOT NULL,
  etag TEXT NOT NULL, modified INTEGER NOT NULL, PRIMARY KEY(upload, number));
"""


class Disk(Component):
    info = Info(
        id="s/disk-python",
        kind="storage",
        version="0.1.0",
        display_name="Folder (Python)",
        description="Buckets in a folder of this server. An example of a storage component in Python.",
        icon="folder",
        contracts={"storage": ["1.0"]},
        stability="experimental",
        instance_schema={
            "type": "object",
            "properties": {
                "folder": {
                    "type": "string",
                    "title": "Folder",
                    "description": "Where the data goes, as a full path. Empty: the instance's own folder.",
                    "default": "",
                },
                "minPartMiB": {
                    "type": "integer",
                    "title": "Smallest upload part (MiB)",
                    "description": "Every part of a multipart upload but the last is at least this big. S3 clients expect 5.",
                    "minimum": 1,
                    "maximum": 5120,
                    "default": 5,
                },
            },
        },
    )

    def __init__(self, env: Env) -> None:
        super().__init__(env)
        self.storage = Storage()

    def validate(self, config: dict[str, Any], binding: bool) -> list[Issue]:
        folder = config.get("folder")
        return [Issue("/folder", "must be a full path, like /srv/buckets", "format")] if folder and not Path(folder).is_absolute() else []

    def configure(self, config: dict[str, Any]) -> None:
        folder = Path(config["folder"]) if config.get("folder") else self.env.state_dir
        if not folder:
            raise ValueError("there is no folder for the data: the host gave no state folder. Set `folder` to a full path")
        self.storage.open(folder, config.get("minPartMiB", 5) * MIB)

    def services(self) -> list[StorageServiceSync]:
        return [self.storage]

    def close(self) -> None:
        self.storage.close()


class Written(NamedTuple):
    file: str
    size: int
    etag: str


class Storage(StorageServiceSync):
    """The storage contract. Calls run in threads: `lock` guards the index, and no bytes are copied while it is held."""

    def __init__(self) -> None:
        self.lock = RLock()
        self.folder: Path | None = None
        self.data: Path
        self.db: sqlite3.Connection
        self.min_part = 0

    def open(self, folder: Path, min_part: int) -> None:
        with self.lock:
            if folder != self.folder:
                db = open_index(folder)
                self.close()
                self.db, self.data, self.folder = db, folder / "data", folder
            self.min_part = min_part

    def close(self) -> None:
        with self.lock:
            if self.folder:
                self.db.close()
                self.folder = None

    # Buckets

    def get_capabilities(self, request: pb.GetCapabilitiesRequest, ctx: Any, /) -> pb.GetCapabilitiesResponse:
        return pb.GetCapabilitiesResponse(
            capabilities=pb.Capabilities(multipart=True, min_part_bytes=self.min_part, server_side_copy=True, user_metadata=True, location="local")
        )

    def validate(self, request: pb.ValidateRequest, ctx: Any, /) -> pb.ValidateResponse:
        problem = bucket_problem(request.spec.bucket if request.spec else "")
        errors = [FieldError(path="/bucket", code="pattern", message=problem)] if problem else []
        return pb.ValidateResponse(diagnostics=Diagnostics(errors=errors))

    def create_bucket(self, request: pb.CreateBucketRequest, ctx: Any, /) -> pb.CreateBucketResponse:
        spec = request.spec or pb.BucketSpec()
        if problem := bucket_problem(spec.bucket):
            raise invalid(f"bucket {spec.bucket!r}: {problem}")
        with self.lock, self.db:
            self.db.execute("INSERT OR IGNORE INTO buckets VALUES (?, ?, ?)", (spec.bucket, now(), json.dumps(dict(spec.labels))))
            return pb.CreateBucketResponse(bucket=self.bucket(spec.bucket))

    def get_bucket(self, request: pb.GetBucketRequest, ctx: Any, /) -> pb.GetBucketResponse:
        with self.lock:
            return pb.GetBucketResponse(bucket=self.bucket(request.bucket))

    def list_buckets(self, request: pb.ListBucketsRequest, ctx: Any, /) -> pb.ListBucketsResponse:
        with self.lock:
            buckets = [to_bucket(row) for row in self.db.execute("SELECT * FROM buckets ORDER BY name")]
        return pb.ListBucketsResponse(buckets=[b for b in buckets if request.labels.items() <= b.labels.items()])

    def delete_bucket(self, request: pb.DeleteBucketRequest, ctx: Any, /) -> pb.DeleteBucketResponse:
        name = request.bucket
        with self.lock, self.db:
            self.bucket(name)
            files = self.db.execute("SELECT file FROM objects WHERE bucket = ?", (name,)).fetchall()
            files += self.db.execute("SELECT file FROM parts JOIN uploads ON upload = id WHERE bucket = ?", (name,)).fetchall()
            uploads = self.db.execute("SELECT count(*) FROM uploads WHERE bucket = ?", (name,)).fetchone()[0]
            if (files or uploads) and not request.force:
                raise ConnectError(Code.FAILED_PRECONDITION, f"bucket {name} is not empty: delete its objects and unfinished uploads first, or use force")
            self.db.execute("DELETE FROM buckets WHERE name = ?", (name,))
        self.remove(*(file for (file,) in files))
        return pb.DeleteBucketResponse()

    def bucket_usage(self, request: pb.BucketUsageRequest, ctx: Any, /) -> pb.BucketUsageResponse:
        name = (request.bucket,)
        with self.lock:
            self.bucket(request.bucket)
            objects, size = self.db.execute("SELECT count(*), coalesce(sum(size), 0) FROM objects WHERE bucket = ?", name).fetchone()
            uploads = self.db.execute("SELECT count(*) FROM uploads WHERE bucket = ?", name).fetchone()[0]
            held = self.db.execute("SELECT coalesce(sum(size), 0) FROM parts JOIN uploads ON upload = id WHERE bucket = ?", name).fetchone()[0]
        return pb.BucketUsageResponse(objects=objects, bytes=size, uploads=uploads, upload_bytes=held, measured_at_ms=now())

    # Objects

    def put_object(self, request: Iterator[pb.PutObjectRequest], ctx: Any, /) -> pb.PutObjectResponse:
        first = next(request, pb.PutObjectRequest()).part
        if not first or first.field != "header":
            raise invalid("the first message of a put must carry the header")
        header = first.value
        key = checked(header.key)
        with self.lock:
            self.bucket(header.bucket)  # before the data, not after all of it arrived
        data = (m.part.value for m in request if m.part and m.part.field == "chunk")
        return pb.PutObjectResponse(object=self.put(header.bucket, key, self.write(data, header.size, header.content_md5), to_json(header.headers)))

    def get_object(self, request: pb.GetObjectRequest, ctx: Any, /) -> Iterator[pb.GetObjectResponse]:
        info, file = self.read(request.bucket, request.key, request.if_match)
        with file:
            start, end = 0, info.size
            if request.has_range:
                start, end = request.range_start, min(request.range_end + 1, info.size)
                if start >= end:
                    raise invalid(f"the range {start} to {request.range_end} is not in the object, which is {info.size} bytes long")
            yield pb.GetObjectResponse(part=Oneof[Literal["info"], pb.ObjectInfo]("info", info))
            file.seek(start)
            while data := file.read(min(MIB, end - start)):
                yield pb.GetObjectResponse(part=Oneof[Literal["chunk"], bytes]("chunk", data))
                start += len(data)

    def head_object(self, request: pb.HeadObjectRequest, ctx: Any, /) -> pb.HeadObjectResponse:
        with self.lock:
            return pb.HeadObjectResponse(object=to_object(self.row(request.bucket, request.key)))

    def list_objects(self, request: pb.ListObjectsRequest, ctx: Any, /) -> pb.ListObjectsResponse:
        prefix, delimiter, after = request.prefix.encode(), request.delimiter.encode(), request.start_after.encode()
        if request.continuation_token:
            try:
                after = bytes.fromhex(request.continuation_token)
            except ValueError:
                raise invalid("continuation_token is not one this component gave: list from the start again") from None
        page = pb.ListObjectsResponse()
        with self.lock:
            self.bucket(request.bucket)
            # One small query per entry, so that a folder of a million keys costs as much as one key. \xff is in no UTF-8 text: past all keys with the prefix.
            next_key = "SELECT * FROM objects WHERE bucket = ? AND key > ? AND key >= ? AND key < ? ORDER BY key LIMIT 1"
            while row := self.db.execute(next_key, (request.bucket, after, prefix, prefix + b"\xff")).fetchone():
                if len(page.objects) + len(page.common_prefixes) == limit(request.max_keys):
                    page.truncated, page.next_continuation_token = True, after.hex()
                    break
                after = row[1]
                folder, found, _ = after[len(prefix) :].partition(delimiter) if delimiter else (b"", b"", b"")
                if found:
                    page.common_prefixes.append((prefix + folder + found).decode())
                    after = prefix + folder + found + b"\xff"
                else:
                    page.objects.append(to_object(row))
        return page

    def delete_object(self, request: pb.DeleteObjectRequest, ctx: Any, /) -> pb.DeleteObjectResponse:
        self.delete(request.bucket, [request.key])
        return pb.DeleteObjectResponse()

    def delete_objects(self, request: pb.DeleteObjectsRequest, ctx: Any, /) -> pb.DeleteObjectsResponse:
        if len(request.keys) > 1000:
            raise invalid(f"{len(request.keys)} keys in one call: send at most 1000")
        self.delete(request.bucket, request.keys)
        return pb.DeleteObjectsResponse(results=[pb.DeleteResult(key=key) for key in request.keys])

    def copy_object(self, request: pb.CopyObjectRequest, ctx: Any, /) -> pb.CopyObjectResponse:
        key = checked(request.dst_key)
        with self.lock:
            self.bucket(request.dst_bucket)
            info, file = self.read(request.src_bucket, request.src_key, request.if_match)
        with file:
            copy = self.write(iter(lambda: file.read(MIB), b""))
        headers = to_json(request.headers if request.replace_headers else info)
        return pb.CopyObjectResponse(object=self.put(request.dst_bucket, key, copy._replace(etag=info.etag), headers, info.parts))

    # Multipart uploads

    def create_multipart_upload(self, request: pb.CreateMultipartUploadRequest, ctx: Any, /) -> pb.CreateMultipartUploadResponse:
        key, upload = checked(request.key), f"{time.time_ns():016x}{secrets.token_hex(8)}"  # sorted by age
        with self.lock, self.db:
            self.bucket(request.bucket)
            self.db.execute("INSERT INTO uploads VALUES (?, ?, ?, ?, ?)", (upload, request.bucket, key, now(), to_json(request.headers)))
        return pb.CreateMultipartUploadResponse(upload_id=upload)

    def upload_part(self, request: Iterator[pb.UploadPartRequest], ctx: Any, /) -> pb.UploadPartResponse:
        first = next(request, pb.UploadPartRequest()).part
        if not first or first.field != "header":
            raise invalid("the first message of a part must carry the header")
        header = first.value
        if not 1 <= header.part_number <= 10000:
            raise invalid(f"part number {header.part_number} is not between 1 and 10000")
        with self.lock:
            self.upload(header)
        part = self.write((m.part.value for m in request if m.part and m.part.field == "chunk"), header.size, header.content_md5)
        slot = (header.upload_id, header.part_number)
        try:
            with self.lock, self.db:
                old = self.db.execute("SELECT file FROM parts WHERE upload = ? AND number = ?", slot).fetchall()
                self.db.execute("INSERT OR REPLACE INTO parts VALUES (?, ?, ?, ?, ?, ?)", (*slot, *part, now()))
        except BaseException as e:
            self.remove(part.file)
            if isinstance(e, sqlite3.IntegrityError):  # aborted or completed while the part arrived
                raise missing("upload", header.upload_id) from None
            raise
        self.remove(*(file for (file,) in old))
        return pb.UploadPartResponse(etag=part.etag)

    def complete_multipart_upload(self, request: pb.CompleteMultipartUploadRequest, ctx: Any, /) -> pb.CompleteMultipartUploadResponse:
        numbers = [p.part_number for p in request.parts]
        if not numbers or numbers != sorted(set(numbers)):
            raise invalid("the parts must be listed once each, in ascending order, and at least one")
        with self.lock:
            headers = self.upload(request)[4]
            have = {n: Written(*row) for n, *row in self.db.execute("SELECT number, file, size, etag FROM parts WHERE upload = ?", (request.upload_id,))}
        for p in request.parts:
            if p.part_number not in have or have[p.part_number].etag != unquoted(p.etag):
                raise invalid(f"part {p.part_number} was not uploaded, or has another ETag than {p.etag}: upload it again")
            if p.part_number != numbers[-1] and have[p.part_number].size < self.min_part:
                raise invalid(f"part {p.part_number} is {have[p.part_number].size} bytes: every part but the last needs {self.min_part} or more")
        parts = [have[n] for n in numbers]
        try:
            whole = self.write(data for p in parts for data in pieces(self.data / p.file))
        except FileNotFoundError:
            raise ConnectError(Code.ABORTED, "the upload changed while it was completed: list its parts and complete it again") from None
        etag = f"{md5(b''.join(bytes.fromhex(p.etag) for p in parts), usedforsecurity=False).hexdigest()}-{len(parts)}"
        done = self.put(request.bucket, request.key.encode(), whole._replace(etag=etag), headers, len(parts), request.upload_id)
        self.remove(*(p.file for p in have.values()))
        return pb.CompleteMultipartUploadResponse(object=done)

    def abort_multipart_upload(self, request: pb.AbortMultipartUploadRequest, ctx: Any, /) -> pb.AbortMultipartUploadResponse:
        files = []
        with self.lock, self.db:
            self.bucket(request.bucket)
            with suppress(ConnectError):  # it is gone already
                self.upload(request)
                files = self.db.execute("SELECT file FROM parts WHERE upload = ?", (request.upload_id,)).fetchall()
                self.db.execute("DELETE FROM uploads WHERE id = ?", (request.upload_id,))
        self.remove(*(file for (file,) in files))
        return pb.AbortMultipartUploadResponse()

    def list_parts(self, request: pb.ListPartsRequest, ctx: Any, /) -> pb.ListPartsResponse:
        most = limit(request.max_parts)
        with self.lock:
            self.upload(request)
            query = "SELECT number, etag, size, modified FROM parts WHERE upload = ? AND number > ? ORDER BY number LIMIT ?"
            rows = self.db.execute(query, (request.upload_id, request.part_number_marker, most + 1)).fetchall()
        parts = [pb.Part(part_number=n, etag=etag, size=size, last_modified_ms=modified) for n, etag, size, modified in rows[:most]]
        more = len(rows) > most
        return pb.ListPartsResponse(parts=parts, truncated=more, next_part_number_marker=parts[-1].part_number if more else 0)

    def list_multipart_uploads(self, request: pb.ListMultipartUploadsRequest, ctx: Any, /) -> pb.ListMultipartUploadsResponse:
        most, prefix = limit(request.max_uploads), request.prefix.encode()
        # Without an upload id the marker is past every upload of its key.
        marker = (request.key_marker.encode(), request.upload_id_marker or ("~" if request.key_marker else ""))
        with self.lock:
            self.bucket(request.bucket)
            query = "SELECT key, id, started FROM uploads WHERE bucket = ? AND key >= ? AND key < ? AND (key, id) > (?, ?) ORDER BY key, id LIMIT ?"
            rows = self.db.execute(query, (request.bucket, prefix, prefix + b"\xff", *marker, most + 1)).fetchall()
        page = pb.ListMultipartUploadsResponse(uploads=[pb.Upload(key=key.decode(), upload_id=i, initiated_ms=started) for key, i, started in rows[:most]])
        if len(rows) > most:
            page.truncated, page.next_key_marker, page.next_upload_id_marker = True, page.uploads[-1].key, page.uploads[-1].upload_id
        return page

    # The index. Call these with the lock held.

    def bucket(self, name: str) -> pb.Bucket:
        row = self.db.execute("SELECT * FROM buckets WHERE name = ?", (name,)).fetchone()
        if not row:
            raise missing("bucket", name)
        return to_bucket(row)

    def row(self, bucket: str, key: str) -> tuple[Any, ...]:
        self.bucket(bucket)
        row: tuple[Any, ...] | None = self.db.execute("SELECT * FROM objects WHERE bucket = ? AND key = ?", (bucket, checked(key))).fetchone()
        if not row:
            raise missing("object", key)
        return row

    def upload(self, r: Any) -> tuple[Any, ...]:
        self.bucket(r.bucket)
        query = "SELECT * FROM uploads WHERE id = ? AND bucket = ? AND key = ?"
        row: tuple[Any, ...] | None = self.db.execute(query, (r.upload_id, r.bucket, r.key.encode())).fetchone()
        if not row:
            raise missing("upload", r.upload_id)
        return row

    # The files.

    def read(self, bucket: str, key: str, if_match: str) -> tuple[pb.ObjectInfo, BinaryIO]:
        with self.lock:  # so that the file is not replaced before it is open
            row = self.row(bucket, key)
            info = to_object(row)
            if if_match and unquoted(if_match) != info.etag:
                raise ConnectError(Code.FAILED_PRECONDITION, f"{key} has the ETag {info.etag}, not {if_match}: it changed since the client read it")
            return info, open(self.data / row[2], "rb")

    def write(self, data: Iterable[bytes], size: int = -1, content_md5: str = "") -> Written:
        """The data in a new file. Nobody sees it until the index names it."""
        file, digest, total = secrets.token_hex(16), md5(usedforsecurity=False), 0
        try:
            with open(self.data / file, "xb") as f:
                for piece in data:
                    f.write(piece)
                    digest.update(piece)
                    total += len(piece)
                f.flush()
                os.fsync(f.fileno())
            if size not in (-1, total):
                raise invalid(f"{total} bytes arrived, but the header says {size}: the data was discarded, send it again")
            if content_md5 and unquoted(content_md5) != digest.hexdigest():
                raise invalid(f"bad digest: content_md5 is {content_md5}, but the data has {digest.hexdigest()}. It was discarded, send it again")
        except BaseException:
            self.remove(file)
            raise
        return Written(file, total, digest.hexdigest())

    def put(self, bucket: str, key: bytes, new: Written, headers: str, parts: int = 0, upload: str = "") -> pb.ObjectInfo:
        """Makes the file the object, in place of the one that was there, and ends the upload it came from."""
        try:
            with self.lock, self.db:
                self.bucket(bucket)  # it may have been deleted meanwhile
                if upload and not self.db.execute("DELETE FROM uploads WHERE id = ?", (upload,)).rowcount:
                    raise missing("upload", upload)
                old = self.db.execute("SELECT file FROM objects WHERE bucket = ? AND key = ?", (bucket, key)).fetchall()
                row = (bucket, key, *new, now(), parts, headers)
                self.db.execute("INSERT OR REPLACE INTO objects VALUES (?, ?, ?, ?, ?, ?, ?, ?)", row)
        except BaseException:
            self.remove(new.file)
            raise
        self.remove(*(file for (file,) in old))
        return to_object(row)

    def delete(self, bucket: str, keys: Iterable[str]) -> None:
        files: list[str] = []
        with self.lock, self.db:
            self.bucket(bucket)
            for key in keys:
                which = (bucket, key.encode())
                files += (file for (file,) in self.db.execute("SELECT file FROM objects WHERE bucket = ? AND key = ?", which))
                self.db.execute("DELETE FROM objects WHERE bucket = ? AND key = ?", which)
        self.remove(*files)

    def remove(self, *files: str) -> None:
        for file in files:
            with suppress(OSError):  # Windows keeps a file that is being read: the next start removes it
                (self.data / file).unlink()


def open_index(folder: Path) -> sqlite3.Connection:
    data, index = folder / "data", folder / "index.db"
    try:
        folder.mkdir(mode=0o700, parents=True, exist_ok=True)
        data.mkdir(exist_ok=True)
        files = os.listdir(data)
    except OSError as e:
        raise ValueError(f"cannot use the folder {folder}: {e}. Choose one that this user may write to") from e
    if files and not index.exists():
        raise ValueError(f"{data} has files, but {index} is missing, which says what they are. Restore it from a backup, or choose an empty folder")
    db = sqlite3.connect(index, check_same_thread=False)
    try:
        db.execute("PRAGMA foreign_keys = ON")
        db.execute("PRAGMA locking_mode = EXCLUSIVE")  # held until the process ends: two instances in one folder would remove each other's files
        db.executescript(f"BEGIN EXCLUSIVE; {SCHEMA} COMMIT;")
        known = {file for (file,) in db.execute("SELECT file FROM objects UNION ALL SELECT file FROM parts")}
    except sqlite3.Error as e:
        db.close()
        raise ValueError(f"cannot open {index}: {e}. If another instance uses this folder, give each its own") from e
    for file in files:  # what a crash left of writes that never finished
        if file not in known and re.fullmatch("[0-9a-f]{32}", file):
            with suppress(OSError):
                (data / file).unlink()
    return db


def bucket_problem(name: str) -> str:
    if not re.fullmatch(r"[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]", name) or ".." in name:
        return "bucket names have 3 to 63 characters of a-z, 0-9, '.' and '-', start and end with a letter or digit, and have no '..'"
    with suppress(ValueError):
        ip_address(name)
        return "bucket names may not look like an IP address"
    return ""


def checked(key: str) -> bytes:
    raw = key.encode()
    if not 1 <= len(raw) <= 1024:
        raise invalid(f"an object's key has 1 to 1024 bytes, this one has {len(raw)}")
    return raw


def pieces(file: Path) -> Iterator[bytes]:
    with open(file, "rb") as f:
        while data := f.read(MIB):
            yield data


def to_bucket(row: tuple[Any, ...]) -> pb.Bucket:
    return pb.Bucket(bucket=row[0], created_at_ms=row[1], labels=json.loads(row[2]))


def to_object(row: tuple[Any, ...]) -> pb.ObjectInfo:
    _, key, _, size, etag, modified, parts, headers = row
    return pb.ObjectInfo(key=key.decode(), size=size, etag=etag, last_modified_ms=modified, parts=parts, **json.loads(headers))


def to_json(h: pb.ObjectHeaders | pb.ObjectInfo | None) -> str:
    if not h:
        return "{}"
    names = ("content_type", "cache_control", "content_disposition", "content_encoding", "content_language")
    return json.dumps({name: getattr(h, name) for name in names} | {"metadata": {k.lower(): v for k, v in h.metadata.items()}})


def missing(what: str, name: str) -> ConnectError:
    return ConnectError(Code.NOT_FOUND, f"{what}: {name}")  # Kild's S3 gateway reads the first word


def invalid(message: str) -> ConnectError:
    return ConnectError(Code.INVALID_ARGUMENT, message)


def unquoted(etag: str) -> str:
    return etag.strip().strip('"').lower()


def limit(asked: int) -> int:
    return asked if 0 < asked <= 1000 else 1000


def now() -> int:
    return time.time_ns() // 1_000_000


def main() -> None:
    serve(Disk)


if __name__ == "__main__":
    main()
