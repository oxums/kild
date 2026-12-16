from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset
from dateutil.parser import isoparse
from typing import cast
import datetime






T = TypeVar("T", bound="SandboxSnapshot")



@_attrs_define
class SandboxSnapshot:
    """ 
        Attributes:
            backend (str):
            cpu (float):
            created_at (datetime.datetime):
            environment_id (str):
            id (str): sbsnap_… id (the backend's checkpoint id).
            image (str):
            memory_bytes (int):
            name (str):
            network (str):
            project_id (str):
            sandbox_id (str): The sandbox it was taken from (it may be gone).
            size_bytes (int):
            created_by (str | Unset):
     """

    backend: str
    cpu: float
    created_at: datetime.datetime
    environment_id: str
    id: str
    image: str
    memory_bytes: int
    name: str
    network: str
    project_id: str
    sandbox_id: str
    size_bytes: int
    created_by: str | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        backend = self.backend

        cpu = self.cpu

        created_at = self.created_at.isoformat()

        environment_id = self.environment_id

        id = self.id

        image = self.image

        memory_bytes = self.memory_bytes

        name = self.name

        network = self.network

        project_id = self.project_id

        sandbox_id = self.sandbox_id

        size_bytes = self.size_bytes

        created_by = self.created_by


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "backend": backend,
            "cpu": cpu,
            "createdAt": created_at,
            "environmentId": environment_id,
            "id": id,
            "image": image,
            "memoryBytes": memory_bytes,
            "name": name,
            "network": network,
            "projectId": project_id,
            "sandboxId": sandbox_id,
            "sizeBytes": size_bytes,
        })
        if created_by is not UNSET:
            field_dict["createdBy"] = created_by

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        backend = d.pop("backend")

        cpu = d.pop("cpu")

        created_at = isoparse(d.pop("createdAt"))




        environment_id = d.pop("environmentId")

        id = d.pop("id")

        image = d.pop("image")

        memory_bytes = d.pop("memoryBytes")

        name = d.pop("name")

        network = d.pop("network")

        project_id = d.pop("projectId")

        sandbox_id = d.pop("sandboxId")

        size_bytes = d.pop("sizeBytes")

        created_by = d.pop("createdBy", UNSET)

        sandbox_snapshot = cls(
            backend=backend,
            cpu=cpu,
            created_at=created_at,
            environment_id=environment_id,
            id=id,
            image=image,
            memory_bytes=memory_bytes,
            name=name,
            network=network,
            project_id=project_id,
            sandbox_id=sandbox_id,
            size_bytes=size_bytes,
            created_by=created_by,
        )

        return sandbox_snapshot

