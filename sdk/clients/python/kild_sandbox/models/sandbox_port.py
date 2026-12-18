from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..models.sandbox_port_state import SandboxPortState
from ..types import UNSET, Unset
from dateutil.parser import isoparse
from typing import cast
import datetime






T = TypeVar("T", bound="SandboxPort")



@_attrs_define
class SandboxPort:
    """ 
        Attributes:
            created_at (datetime.datetime):
            host (str): Its generated host: sandbox.ports.host_pattern under the base of the publisher it was made for
                (via).
            port (int):
            public (bool): false: requests need the sandbox's access token.
            router (str): The router (ingress instance) that serves it.
            state (SandboxPortState): ready: the router serves it. paused: the sandbox is paused and the URL shows an
                Offline page. provisioning: it opens once the sandbox runs.
            url (str): https://<host>.
            created_by (str | Unset):
            domain (str | Unset): A custom domain that serves it too. It needs a CNAME record to host; the router gets its
                certificate as for a service's custom domain.
            error (str | Unset): What the router reported when it was last provisioned.
            message (str | Unset): What is wrong and how to fix it, or what it waits for.
            via (str | Unset): The publisher its host was made for (D126): router, or an n/cf or n/ts instance id. Empty:
                router (made before D126).
     """

    created_at: datetime.datetime
    host: str
    port: int
    public: bool
    router: str
    state: SandboxPortState
    url: str
    created_by: str | Unset = UNSET
    domain: str | Unset = UNSET
    error: str | Unset = UNSET
    message: str | Unset = UNSET
    via: str | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        created_at = self.created_at.isoformat()

        host = self.host

        port = self.port

        public = self.public

        router = self.router

        state = self.state.value

        url = self.url

        created_by = self.created_by

        domain = self.domain

        error = self.error

        message = self.message

        via = self.via


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "createdAt": created_at,
            "host": host,
            "port": port,
            "public": public,
            "router": router,
            "state": state,
            "url": url,
        })
        if created_by is not UNSET:
            field_dict["createdBy"] = created_by
        if domain is not UNSET:
            field_dict["domain"] = domain
        if error is not UNSET:
            field_dict["error"] = error
        if message is not UNSET:
            field_dict["message"] = message
        if via is not UNSET:
            field_dict["via"] = via

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        created_at = isoparse(d.pop("createdAt"))




        host = d.pop("host")

        port = d.pop("port")

        public = d.pop("public")

        router = d.pop("router")

        state = SandboxPortState(d.pop("state"))




        url = d.pop("url")

        created_by = d.pop("createdBy", UNSET)

        domain = d.pop("domain", UNSET)

        error = d.pop("error", UNSET)

        message = d.pop("message", UNSET)

        via = d.pop("via", UNSET)

        sandbox_port = cls(
            created_at=created_at,
            host=host,
            port=port,
            public=public,
            router=router,
            state=state,
            url=url,
            created_by=created_by,
            domain=domain,
            error=error,
            message=message,
            via=via,
        )

        return sandbox_port

