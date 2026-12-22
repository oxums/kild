"""e/hello-egress: an egress component, the smallest useful one.

Every project gets an l7 path: its TCP is redirected to `port` on the network's gateway, where a real component
would run its proxy. Paths are kept in the instance's state folder, so a project keeps its path across restarts.
"""

import json
import os
from ipaddress import ip_address
from threading import Lock
from typing import Any

from kild_component import Code, Component, ConnectError, Env, Info, Issue, serve
from kild_component.gen.kild.egress.v1.egress_connect import EgressServiceSync
from kild_component.gen.kild.egress.v1.egress_pb import (
    Capabilities,
    EnsureRequest,
    EnsureResponse,
    GetCapabilitiesRequest,
    GetCapabilitiesResponse,
    GetStatusRequest,
    GetStatusResponse,
    PathKind,
    PathStatus,
    ReleaseRequest,
    ReleaseResponse,
)
from kild_component.gen.kild.network.v1.network_pb import EgressPath


class HelloEgress(Component):
    info = Info(
        id="e/hello-egress",
        kind="egress",
        version="0.1.0",
        display_name="Hello egress",
        description="Example egress component written in Python.",
        icon="globe",
        contracts={"egress": ["1.0"]},
        stability="experimental",
        live_reload=True,
        instance_schema={
            "type": "object",
            "properties": {
                "port": {
                    "type": "integer",
                    "title": "Proxy port",
                    "description": "Where project TCP is redirected.",
                    "minimum": 1,
                    "maximum": 65535,
                    "default": 3128,
                },
                "publicAddress": {
                    "type": "string",
                    "title": "Public address",
                    "description": "The address the outside sees, if known.",
                    "default": "",
                },
            },
        },
    )

    def __init__(self, env: Env) -> None:
        super().__init__(env)
        self.port, self.public_address = 3128, ""

    def configure(self, config: dict[str, Any]) -> None:
        self.port, self.public_address = config.get("port", 3128), config.get("publicAddress", "")
        self.env.log.info("configured", extra={"port": self.port})

    def validate(self, config: dict[str, Any], binding: bool) -> list[Issue]:
        try:
            ip_address(config.get("publicAddress") or "0.0.0.0")
        except ValueError:
            return [Issue("/publicAddress", "must be an IP address, like 203.0.113.7", "format")]
        return []

    def services(self) -> list[EgressServiceSync]:
        return [Paths(self)]


class Paths(EgressServiceSync):
    """The egress contract. Each call runs in a thread of its own, so it may block, and what calls share needs a lock."""

    def __init__(self, component: HelloEgress) -> None:
        self.component = component
        self.lock = Lock()
        self.file = component.env.state_dir / "paths.json" if component.env.state_dir else None
        self.paths: dict[str, str] = {}  # project -> path id
        if self.file and self.file.exists():
            self.paths = json.loads(self.file.read_text("utf-8"))

    def save(self) -> None:
        if self.file:
            new = self.file.with_suffix(".new")
            new.write_text(json.dumps(self.paths), "utf-8")
            os.replace(new, self.file)  # a crash leaves the old file or the new one, never half of one

    def get_capabilities(self, request: GetCapabilitiesRequest, ctx: Any, /) -> GetCapabilitiesResponse:
        return GetCapabilitiesResponse(capabilities=Capabilities(kinds=[PathKind.L7], stable_ip=self.component.public_address != ""))

    def ensure(self, request: EnsureRequest, ctx: Any, /) -> EnsureResponse:
        if not request.project_id:
            raise ConnectError(Code.INVALID_ARGUMENT, "project_id is required")
        with self.lock:
            path = self.paths.setdefault(request.project_id, f"hello-{request.project_id}")
            self.save()
        return EnsureResponse(path=EgressPath(id=path, redirect_tcp_port=self.component.port), public_address=self.component.public_address)

    def release(self, request: ReleaseRequest, ctx: Any, /) -> ReleaseResponse:
        with self.lock:
            self.paths.pop(request.project_id, None)
            self.save()
        return ReleaseResponse()

    def get_status(self, request: GetStatusRequest, ctx: Any, /) -> GetStatusResponse:
        address = self.component.public_address
        with self.lock:
            return GetStatusResponse(paths=[PathStatus(project_id=p, path_id=i, ready=True, public_address=address) for p, i in self.paths.items()])


def main() -> None:
    serve(HelloEgress)


if __name__ == "__main__":
    main()
