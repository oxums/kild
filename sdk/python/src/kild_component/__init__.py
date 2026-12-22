"""Write Kild components in Python. Start with `Component` and `serve`; README.md has the rest."""

from connectrpc.code import Code
from connectrpc.errors import ConnectError
from connectrpc.request import RequestContext
from protobuf import Oneof

from ._serve import serve
from .component import Component, Env, Info
from .gen.kild.component.v1.component_pb import Option, ResolveOptionsRequest, TestConfigResponse, TestStep
from .schema import Issue

__all__ = [
    "Code",
    "Component",
    "ConnectError",
    "Env",
    "Info",
    "Issue",
    "Oneof",
    "Option",
    "RequestContext",
    "ResolveOptionsRequest",
    "TestConfigResponse",
    "TestStep",
    "serve",
]
