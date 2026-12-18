from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..models.sandbox_network import SandboxNetwork
from ..models.sandbox_state import SandboxState
from ..types import UNSET, Unset
from dateutil.parser import isoparse
from typing import cast
import datetime

if TYPE_CHECKING:
  from ..models.sandbox_metadata import SandboxMetadata
  from ..models.sandbox_port import SandboxPort





T = TypeVar("T", bound="Sandbox")



@_attrs_define
class Sandbox:
    """ 
        Attributes:
            backend (str): The container backend instance it runs on.
            can_checkpoint (bool): Its backend can pause, resume and snapshot it.
            cpu (float): vCPUs.
            created_at (datetime.datetime):
            environment_id (str):
            id (str): sandbox_… id.
            image (str):
            memory_bytes (int):
            name (str):
            network (SandboxNetwork):
            project_id (str):
            state (SandboxState):
            timeout_at (datetime.datetime): When sandbox.timeout_action happens unless setTimeout moves it.
            updated_at (datetime.datetime):
            created_by (str | Unset):
            from_snapshot (str | Unset): The snapshot it started from.
            message (str | Unset): What it is doing, or what went wrong and how to fix it.
            metadata (SandboxMetadata | Unset): The caller's own key/values (E2B metadata).
            paused_at (datetime.datetime | Unset):
            ports (list[SandboxPort] | None | Unset): Its exposed ports (POST /v1/sandboxes/{id}/ports).
     """

    backend: str
    can_checkpoint: bool
    cpu: float
    created_at: datetime.datetime
    environment_id: str
    id: str
    image: str
    memory_bytes: int
    name: str
    network: SandboxNetwork
    project_id: str
    state: SandboxState
    timeout_at: datetime.datetime
    updated_at: datetime.datetime
    created_by: str | Unset = UNSET
    from_snapshot: str | Unset = UNSET
    message: str | Unset = UNSET
    metadata: SandboxMetadata | Unset = UNSET
    paused_at: datetime.datetime | Unset = UNSET
    ports: list[SandboxPort] | None | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        from ..models.sandbox_metadata import SandboxMetadata
        from ..models.sandbox_port import SandboxPort
        backend = self.backend

        can_checkpoint = self.can_checkpoint

        cpu = self.cpu

        created_at = self.created_at.isoformat()

        environment_id = self.environment_id

        id = self.id

        image = self.image

        memory_bytes = self.memory_bytes

        name = self.name

        network = self.network.value

        project_id = self.project_id

        state = self.state.value

        timeout_at = self.timeout_at.isoformat()

        updated_at = self.updated_at.isoformat()

        created_by = self.created_by

        from_snapshot = self.from_snapshot

        message = self.message

        metadata: dict[str, Any] | Unset = UNSET
        if not isinstance(self.metadata, Unset):
            metadata = self.metadata.to_dict()

        paused_at: str | Unset = UNSET
        if not isinstance(self.paused_at, Unset):
            paused_at = self.paused_at.isoformat()

        ports: list[dict[str, Any]] | None | Unset
        if isinstance(self.ports, Unset):
            ports = UNSET
        elif isinstance(self.ports, list):
            ports = []
            for ports_type_0_item_data in self.ports:
                ports_type_0_item = ports_type_0_item_data.to_dict()
                ports.append(ports_type_0_item)


        else:
            ports = self.ports


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "backend": backend,
            "canCheckpoint": can_checkpoint,
            "cpu": cpu,
            "createdAt": created_at,
            "environmentId": environment_id,
            "id": id,
            "image": image,
            "memoryBytes": memory_bytes,
            "name": name,
            "network": network,
            "projectId": project_id,
            "state": state,
            "timeoutAt": timeout_at,
            "updatedAt": updated_at,
        })
        if created_by is not UNSET:
            field_dict["createdBy"] = created_by
        if from_snapshot is not UNSET:
            field_dict["fromSnapshot"] = from_snapshot
        if message is not UNSET:
            field_dict["message"] = message
        if metadata is not UNSET:
            field_dict["metadata"] = metadata
        if paused_at is not UNSET:
            field_dict["pausedAt"] = paused_at
        if ports is not UNSET:
            field_dict["ports"] = ports

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.sandbox_metadata import SandboxMetadata
        from ..models.sandbox_port import SandboxPort
        d = dict(src_dict)
        backend = d.pop("backend")

        can_checkpoint = d.pop("canCheckpoint")

        cpu = d.pop("cpu")

        created_at = isoparse(d.pop("createdAt"))




        environment_id = d.pop("environmentId")

        id = d.pop("id")

        image = d.pop("image")

        memory_bytes = d.pop("memoryBytes")

        name = d.pop("name")

        network = SandboxNetwork(d.pop("network"))




        project_id = d.pop("projectId")

        state = SandboxState(d.pop("state"))




        timeout_at = isoparse(d.pop("timeoutAt"))




        updated_at = isoparse(d.pop("updatedAt"))




        created_by = d.pop("createdBy", UNSET)

        from_snapshot = d.pop("fromSnapshot", UNSET)

        message = d.pop("message", UNSET)

        _metadata = d.pop("metadata", UNSET)
        metadata: SandboxMetadata | Unset
        if isinstance(_metadata,  Unset):
            metadata = UNSET
        else:
            metadata = SandboxMetadata.from_dict(_metadata)




        _paused_at = d.pop("pausedAt", UNSET)
        paused_at: datetime.datetime | Unset
        if isinstance(_paused_at,  Unset):
            paused_at = UNSET
        else:
            paused_at = isoparse(_paused_at)




        def _parse_ports(data: object) -> list[SandboxPort] | None | Unset:
            if data is None:
                return data
            if isinstance(data, Unset):
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                ports_type_0 = []
                _ports_type_0 = data
                for ports_type_0_item_data in (_ports_type_0):
                    ports_type_0_item = SandboxPort.from_dict(ports_type_0_item_data)



                    ports_type_0.append(ports_type_0_item)

                return ports_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[SandboxPort] | None | Unset, data)

        ports = _parse_ports(d.pop("ports", UNSET))


        sandbox = cls(
            backend=backend,
            can_checkpoint=can_checkpoint,
            cpu=cpu,
            created_at=created_at,
            environment_id=environment_id,
            id=id,
            image=image,
            memory_bytes=memory_bytes,
            name=name,
            network=network,
            project_id=project_id,
            state=state,
            timeout_at=timeout_at,
            updated_at=updated_at,
            created_by=created_by,
            from_snapshot=from_snapshot,
            message=message,
            metadata=metadata,
            paused_at=paused_at,
            ports=ports,
        )

        return sandbox

