from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset






T = TypeVar("T", bound="FileEntry")



@_attrs_define
class FileEntry:
    """ 
        Attributes:
            gid (int):
            is_dir (bool):
            is_link (bool):
            mode (int): Permission bits (0o755 is 493).
            mode_text (str): Like ls -l: drwxr-xr-x.
            modified_ms (int):
            name (str):
            path (str):
            persistent (bool): Inside a volume or a file mount: survives a redeploy. Always true for a volume.
            size (int):
            special (bool): A device, socket, pipe or a /proc, /sys, /dev path: listed, never opened.
            uid (int):
            link_target (str | Unset):
            mount (str | Unset): volume or file when this path is where one is mounted.
            sealed (bool | Unset): A file mount holding a sealed secret: reading it needs the editor role.
     """

    gid: int
    is_dir: bool
    is_link: bool
    mode: int
    mode_text: str
    modified_ms: int
    name: str
    path: str
    persistent: bool
    size: int
    special: bool
    uid: int
    link_target: str | Unset = UNSET
    mount: str | Unset = UNSET
    sealed: bool | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        gid = self.gid

        is_dir = self.is_dir

        is_link = self.is_link

        mode = self.mode

        mode_text = self.mode_text

        modified_ms = self.modified_ms

        name = self.name

        path = self.path

        persistent = self.persistent

        size = self.size

        special = self.special

        uid = self.uid

        link_target = self.link_target

        mount = self.mount

        sealed = self.sealed


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "gid": gid,
            "isDir": is_dir,
            "isLink": is_link,
            "mode": mode,
            "modeText": mode_text,
            "modifiedMs": modified_ms,
            "name": name,
            "path": path,
            "persistent": persistent,
            "size": size,
            "special": special,
            "uid": uid,
        })
        if link_target is not UNSET:
            field_dict["linkTarget"] = link_target
        if mount is not UNSET:
            field_dict["mount"] = mount
        if sealed is not UNSET:
            field_dict["sealed"] = sealed

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        gid = d.pop("gid")

        is_dir = d.pop("isDir")

        is_link = d.pop("isLink")

        mode = d.pop("mode")

        mode_text = d.pop("modeText")

        modified_ms = d.pop("modifiedMs")

        name = d.pop("name")

        path = d.pop("path")

        persistent = d.pop("persistent")

        size = d.pop("size")

        special = d.pop("special")

        uid = d.pop("uid")

        link_target = d.pop("linkTarget", UNSET)

        mount = d.pop("mount", UNSET)

        sealed = d.pop("sealed", UNSET)

        file_entry = cls(
            gid=gid,
            is_dir=is_dir,
            is_link=is_link,
            mode=mode,
            mode_text=mode_text,
            modified_ms=modified_ms,
            name=name,
            path=path,
            persistent=persistent,
            size=size,
            special=special,
            uid=uid,
            link_target=link_target,
            mount=mount,
            sealed=sealed,
        )

        return file_entry

