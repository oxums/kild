from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..models.sandbox_create_network import SandboxCreateNetwork
from ..types import UNSET, Unset
from typing import cast

if TYPE_CHECKING:
  from ..models.sandbox_create_env import SandboxCreateEnv
  from ..models.sandbox_create_metadata import SandboxCreateMetadata





T = TypeVar("T", bound="SandboxCreate")



@_attrs_define
class SandboxCreate:
    """ 
        Attributes:
            cpu (float | Unset): vCPUs. Default: sandbox.cpu.default (with snapshot: the snapshot's); at most
                sandbox.cpu.max.
            env (SandboxCreateEnv | Unset): Environment variables of its main process and every command. With snapshot:
                every command gets them, but the restored main process keeps the environment it was saved with.
            image (str | Unset): Image to start from. Default: sandbox.image. Ignored with snapshot.
            memory_bytes (int | Unset): Default: sandbox.memory.default (with snapshot: the snapshot's, and never less); at
                most sandbox.memory.max.
            metadata (SandboxCreateMetadata | Unset): Your own key/values, returned as given.
            name (str | Unset): Display name. Default: the id's last characters.
            network (SandboxCreateNetwork | Unset): Default: sandbox.network (with snapshot: the snapshot's; a snapshot
                saved with none cannot start networked, nor the other way round).
            snapshot (str | Unset): Start from this snapshot instead: its memory and files, exactly as they were.
            timeout_seconds (int | Unset): Lifetime before sandbox.timeout_action. Default: sandbox.timeout; at most
                sandbox.timeout_max.
     """

    cpu: float | Unset = UNSET
    env: SandboxCreateEnv | Unset = UNSET
    image: str | Unset = UNSET
    memory_bytes: int | Unset = UNSET
    metadata: SandboxCreateMetadata | Unset = UNSET
    name: str | Unset = UNSET
    network: SandboxCreateNetwork | Unset = UNSET
    snapshot: str | Unset = UNSET
    timeout_seconds: int | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        from ..models.sandbox_create_env import SandboxCreateEnv
        from ..models.sandbox_create_metadata import SandboxCreateMetadata
        cpu = self.cpu

        env: dict[str, Any] | Unset = UNSET
        if not isinstance(self.env, Unset):
            env = self.env.to_dict()

        image = self.image

        memory_bytes = self.memory_bytes

        metadata: dict[str, Any] | Unset = UNSET
        if not isinstance(self.metadata, Unset):
            metadata = self.metadata.to_dict()

        name = self.name

        network: str | Unset = UNSET
        if not isinstance(self.network, Unset):
            network = self.network.value


        snapshot = self.snapshot

        timeout_seconds = self.timeout_seconds


        field_dict: dict[str, Any] = {}

        field_dict.update({
        })
        if cpu is not UNSET:
            field_dict["cpu"] = cpu
        if env is not UNSET:
            field_dict["env"] = env
        if image is not UNSET:
            field_dict["image"] = image
        if memory_bytes is not UNSET:
            field_dict["memoryBytes"] = memory_bytes
        if metadata is not UNSET:
            field_dict["metadata"] = metadata
        if name is not UNSET:
            field_dict["name"] = name
        if network is not UNSET:
            field_dict["network"] = network
        if snapshot is not UNSET:
            field_dict["snapshot"] = snapshot
        if timeout_seconds is not UNSET:
            field_dict["timeoutSeconds"] = timeout_seconds

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.sandbox_create_env import SandboxCreateEnv
        from ..models.sandbox_create_metadata import SandboxCreateMetadata
        d = dict(src_dict)
        cpu = d.pop("cpu", UNSET)

        _env = d.pop("env", UNSET)
        env: SandboxCreateEnv | Unset
        if isinstance(_env,  Unset):
            env = UNSET
        else:
            env = SandboxCreateEnv.from_dict(_env)




        image = d.pop("image", UNSET)

        memory_bytes = d.pop("memoryBytes", UNSET)

        _metadata = d.pop("metadata", UNSET)
        metadata: SandboxCreateMetadata | Unset
        if isinstance(_metadata,  Unset):
            metadata = UNSET
        else:
            metadata = SandboxCreateMetadata.from_dict(_metadata)




        name = d.pop("name", UNSET)

        _network = d.pop("network", UNSET)
        network: SandboxCreateNetwork | Unset
        if isinstance(_network,  Unset):
            network = UNSET
        else:
            network = SandboxCreateNetwork(_network)




        snapshot = d.pop("snapshot", UNSET)

        timeout_seconds = d.pop("timeoutSeconds", UNSET)

        sandbox_create = cls(
            cpu=cpu,
            env=env,
            image=image,
            memory_bytes=memory_bytes,
            metadata=metadata,
            name=name,
            network=network,
            snapshot=snapshot,
            timeout_seconds=timeout_seconds,
        )

        return sandbox_create

