from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset
from typing import cast

if TYPE_CHECKING:
  from ..models.mount import Mount
  from ..models.replica import Replica





T = TypeVar("T", bound="FileTargetView")



@_attrs_define
class FileTargetView:
    """ 
        Attributes:
            database (bool): These are a database's files: writing them while it runs corrupts it.
            ephemeral (bool): What is written outside a mount is lost on the next deploy.
            kind (str): service or volume.
            max_edit_bytes (int):
            max_preview_bytes (int):
            max_upload_bytes (int):
            name (str):
            read_only (bool): Writes are off here (files.read_only, or no editor role).
            resource_id (str):
            mounts (list[Mount] | None | Unset):
            replica (int | Unset):
            replicas (list[Replica] | None | Unset):
     """

    database: bool
    ephemeral: bool
    kind: str
    max_edit_bytes: int
    max_preview_bytes: int
    max_upload_bytes: int
    name: str
    read_only: bool
    resource_id: str
    mounts: list[Mount] | None | Unset = UNSET
    replica: int | Unset = UNSET
    replicas: list[Replica] | None | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        from ..models.mount import Mount
        from ..models.replica import Replica
        database = self.database

        ephemeral = self.ephemeral

        kind = self.kind

        max_edit_bytes = self.max_edit_bytes

        max_preview_bytes = self.max_preview_bytes

        max_upload_bytes = self.max_upload_bytes

        name = self.name

        read_only = self.read_only

        resource_id = self.resource_id

        mounts: list[dict[str, Any]] | None | Unset
        if isinstance(self.mounts, Unset):
            mounts = UNSET
        elif isinstance(self.mounts, list):
            mounts = []
            for mounts_type_0_item_data in self.mounts:
                mounts_type_0_item = mounts_type_0_item_data.to_dict()
                mounts.append(mounts_type_0_item)


        else:
            mounts = self.mounts

        replica = self.replica

        replicas: list[dict[str, Any]] | None | Unset
        if isinstance(self.replicas, Unset):
            replicas = UNSET
        elif isinstance(self.replicas, list):
            replicas = []
            for replicas_type_0_item_data in self.replicas:
                replicas_type_0_item = replicas_type_0_item_data.to_dict()
                replicas.append(replicas_type_0_item)


        else:
            replicas = self.replicas


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "database": database,
            "ephemeral": ephemeral,
            "kind": kind,
            "maxEditBytes": max_edit_bytes,
            "maxPreviewBytes": max_preview_bytes,
            "maxUploadBytes": max_upload_bytes,
            "name": name,
            "readOnly": read_only,
            "resourceId": resource_id,
        })
        if mounts is not UNSET:
            field_dict["mounts"] = mounts
        if replica is not UNSET:
            field_dict["replica"] = replica
        if replicas is not UNSET:
            field_dict["replicas"] = replicas

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.mount import Mount
        from ..models.replica import Replica
        d = dict(src_dict)
        database = d.pop("database")

        ephemeral = d.pop("ephemeral")

        kind = d.pop("kind")

        max_edit_bytes = d.pop("maxEditBytes")

        max_preview_bytes = d.pop("maxPreviewBytes")

        max_upload_bytes = d.pop("maxUploadBytes")

        name = d.pop("name")

        read_only = d.pop("readOnly")

        resource_id = d.pop("resourceId")

        def _parse_mounts(data: object) -> list[Mount] | None | Unset:
            if data is None:
                return data
            if isinstance(data, Unset):
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                mounts_type_0 = []
                _mounts_type_0 = data
                for mounts_type_0_item_data in (_mounts_type_0):
                    mounts_type_0_item = Mount.from_dict(mounts_type_0_item_data)



                    mounts_type_0.append(mounts_type_0_item)

                return mounts_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[Mount] | None | Unset, data)

        mounts = _parse_mounts(d.pop("mounts", UNSET))


        replica = d.pop("replica", UNSET)

        def _parse_replicas(data: object) -> list[Replica] | None | Unset:
            if data is None:
                return data
            if isinstance(data, Unset):
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                replicas_type_0 = []
                _replicas_type_0 = data
                for replicas_type_0_item_data in (_replicas_type_0):
                    replicas_type_0_item = Replica.from_dict(replicas_type_0_item_data)



                    replicas_type_0.append(replicas_type_0_item)

                return replicas_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[Replica] | None | Unset, data)

        replicas = _parse_replicas(d.pop("replicas", UNSET))


        file_target_view = cls(
            database=database,
            ephemeral=ephemeral,
            kind=kind,
            max_edit_bytes=max_edit_bytes,
            max_preview_bytes=max_preview_bytes,
            max_upload_bytes=max_upload_bytes,
            name=name,
            read_only=read_only,
            resource_id=resource_id,
            mounts=mounts,
            replica=replica,
            replicas=replicas,
        )

        return file_target_view

