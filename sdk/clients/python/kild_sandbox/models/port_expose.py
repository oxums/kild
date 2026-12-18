from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset






T = TypeVar("T", bound="PortExpose")



@_attrs_define
class PortExpose:
    """ 
        Attributes:
            port (int): The port the app listens on inside the sandbox (on 0.0.0.0 or ::, not 127.0.0.1).
            domain (str | Unset): Also serve it on this custom domain (CNAME it to the generated host).
            public (bool | Unset): Default: sandbox.ports.visibility (private).
            via (str | Unset): Publish it through router, an n/cf instance (a name under its wildcard, through Cloudflare
                Tunnel) or an n/ts instance (a Tailscale Service on your tailnet). Default: net.publish.sandbox_ports, else
                net.publish.via. Exposing an exposed port again with another via moves it.
     """

    port: int
    domain: str | Unset = UNSET
    public: bool | Unset = UNSET
    via: str | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        port = self.port

        domain = self.domain

        public = self.public

        via = self.via


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "port": port,
        })
        if domain is not UNSET:
            field_dict["domain"] = domain
        if public is not UNSET:
            field_dict["public"] = public
        if via is not UNSET:
            field_dict["via"] = via

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        port = d.pop("port")

        domain = d.pop("domain", UNSET)

        public = d.pop("public", UNSET)

        via = d.pop("via", UNSET)

        port_expose = cls(
            port=port,
            domain=domain,
            public=public,
            via=via,
        )

        return port_expose

