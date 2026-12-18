from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..models.sandbox_port_exposed_state import SandboxPortExposedState
from ..types import UNSET, Unset
from dateutil.parser import isoparse
from typing import cast
import datetime






T = TypeVar("T", bound="SandboxPortExposed")



@_attrs_define
class SandboxPortExposed:
    """ 
        Attributes:
            created_at (datetime.datetime):
            host (str): Its generated host: sandbox.ports.host_pattern under the base of the publisher it was made for
                (via).
            open_url (str): The URL to open in a browser: for a private port it carries ?kild_token=, which sets a cookie
                and lets that browser in.
            port (int):
            public (bool): false: requests need the sandbox's access token.
            router (str): The router (ingress instance) that serves it.
            state (SandboxPortExposedState): ready: the router serves it. paused: the sandbox is paused and the URL shows an
                Offline page. provisioning: it opens once the sandbox runs.
            url (str): https://<host>.
            access_token (str | Unset): Private ports: send it in the X-Kild-Access-Token header.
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
    open_url: str
    port: int
    public: bool
    router: str
    state: SandboxPortExposedState
    url: str
    access_token: str | Unset = UNSET
    created_by: str | Unset = UNSET
    domain: str | Unset = UNSET
    error: str | Unset = UNSET
    message: str | Unset = UNSET
    via: str | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        created_at = self.created_at.isoformat()

        host = self.host

        open_url = self.open_url

        port = self.port

        public = self.public

        router = self.router

        state = self.state.value

        url = self.url

        access_token = self.access_token

        created_by = self.created_by

        domain = self.domain

        error = self.error

        message = self.message

        via = self.via


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "createdAt": created_at,
            "host": host,
            "openUrl": open_url,
            "port": port,
            "public": public,
            "router": router,
            "state": state,
            "url": url,
        })
        if access_token is not UNSET:
            field_dict["accessToken"] = access_token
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

        open_url = d.pop("openUrl")

        port = d.pop("port")

        public = d.pop("public")

        router = d.pop("router")

        state = SandboxPortExposedState(d.pop("state"))




        url = d.pop("url")

        access_token = d.pop("accessToken", UNSET)

        created_by = d.pop("createdBy", UNSET)

        domain = d.pop("domain", UNSET)

        error = d.pop("error", UNSET)

        message = d.pop("message", UNSET)

        via = d.pop("via", UNSET)

        sandbox_port_exposed = cls(
            created_at=created_at,
            host=host,
            open_url=open_url,
            port=port,
            public=public,
            router=router,
            state=state,
            url=url,
            access_token=access_token,
            created_by=created_by,
            domain=domain,
            error=error,
            message=message,
            via=via,
        )

        return sandbox_port_exposed

