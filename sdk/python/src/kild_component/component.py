"""What a component's author writes: a subclass of Component."""

import logging
from collections.abc import Awaitable, Mapping, Sequence
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Protocol

from connectrpc.code import Code
from connectrpc.errors import ConnectError
from protobuf import DescService

from .gen.kild.component.v1.component_pb import Option, ResolveOptionsRequest, TestConfigResponse
from .schema import Issue


@dataclass(frozen=True, kw_only=True)
class Info:
    """What the component is. The "component" contract is added for you."""

    id: str  # "e/hello-egress"
    kind: str  # "egress"
    version: str
    display_name: str = ""
    description: str = ""
    icon: str = ""
    docs_url: str = ""
    role: str = ""  # ingress only: "router" or "exposure"
    contracts: Mapping[str, Sequence[str]]  # {"egress": ["1.0"]}
    # JSON Schema 2020-12, the part the form can show. Give every field a default, so the empty form is valid.
    instance_schema: Mapping[str, Any] = field(default_factory=lambda: {"type": "object"})
    binding_schema: Mapping[str, Any] | None = None
    config_version: int = 1
    live_reload: bool = False  # configure may be called again while it runs
    provides: Sequence[str] = ()
    stability: str = ""  # "stable" (or empty), "beta" or "experimental"


@dataclass(frozen=True)
class Env:
    """What the host gives an instance."""

    instance_id: str
    state_dir: Path | None  # kept across restarts; None when the host only asks what the component is
    log: logging.Logger


class Service(Protocol):
    """An object of a class that inherits from a generated service, like EgressServiceSync."""

    @classmethod
    def desc(cls) -> DescService: ...


class Component:
    """A component. Set `info`, write `configure` and `services`; the rest is optional.

    Every method below may be `def` or `async def`. A `def` runs in a thread, so it may block.
    """

    info: Info
    grace: float = 3.0  # seconds a stop waits for running calls; keep it below the host's component.stop.timeout
    threads: int = 64  # how many calls of `def` handlers run at once

    def __init__(self, env: Env) -> None:
        self.env = env

    def configure(self, config: dict[str, Any]) -> Awaitable[None] | None:
        """Applies a configuration that passed the checks. Raise to refuse it: the old one stays in use."""
        return None

    def services(self) -> Sequence[Service]:
        """Your kind's services. A method you leave out answers `unimplemented`."""
        return ()

    def validate(self, config: dict[str, Any], binding: bool) -> Awaitable[list[Issue]] | list[Issue]:
        """Checks the schema cannot express. Runs when the schema's own passed."""
        return []

    def test(self, config: dict[str, Any]) -> Awaitable[TestConfigResponse] | TestConfigResponse:
        """The "Test connection" button. It must not change anything."""
        return TestConfigResponse(ok=True, message="Config is valid")

    def resolve_options(self, request: ResolveOptionsRequest) -> Awaitable[list[Option]] | list[Option]:
        """Fills the dropdowns of fields with x-options."""
        raise ConnectError(Code.UNIMPLEMENTED, "this component has no dynamic options")

    def migrate(self, from_version: int, config: dict[str, Any]) -> Awaitable[tuple[dict[str, Any], list[str]]] | tuple[dict[str, Any], list[str]]:
        """Brings a configuration of an older version to info.config_version. Returns it, and notes for the admin."""
        raise ConnectError(Code.UNIMPLEMENTED, f"cannot migrate config from version {from_version}")

    def reconcile(self, desired: Any) -> Awaitable[list[str]] | list[str]:
        """Called after every start with what should exist (None when the host has nothing yet). Returns what it changed."""
        return []

    def health(self) -> Awaitable[None] | None:
        """Called every few seconds once configured. Raise when something is wrong."""
        return None

    def close(self) -> Awaitable[None] | None:
        """Runs on a stop, when the running calls ended or `grace` is over. It has one second."""
        return None
