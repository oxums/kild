from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ...client import AuthenticatedClient, Client
from ...types import Response, UNSET
from ... import errors

from ...models.port_expose import PortExpose
from ...models.problem import Problem
from ...models.sandbox_port_exposed import SandboxPortExposed
from typing import cast



def _get_kwargs(
    id: str,
    *,
    body: PortExpose,

) -> dict[str, Any]:
    headers: dict[str, Any] = {}


    

    

    _kwargs: dict[str, Any] = {
        "method": "post",
        "url": "/v1/sandboxes/{id}/ports".format(id=quote(str(id), safe=""),),
    }

    _kwargs["json"] = body.to_dict()


    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Problem | SandboxPortExposed:
    if response.status_code == 200:
        response_200 = SandboxPortExposed.from_dict(response.json())



        return response_200

    response_default = Problem.from_dict(response.json())



    return response_default



def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[Problem | SandboxPortExposed]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    body: PortExpose,

) -> Response[Problem | SandboxPortExposed]:
    """ Expose a sandbox port

     Puts the port on https://<sandbox.ports.host_pattern>.<ui.forms.domains.base> (E2B's getHost) and
    answers once the router serves it: no deploy. Exposing an exposed port again changes its domain and
    access. Private (the default, sandbox.ports.visibility) needs the access token: header X-Kild-
    Access-Token, or open openUrl in a browser once. The route goes while the sandbox is paused and
    comes back on resume. At most sandbox.ports.max_per_sandbox. Needs the editor role.

    Args:
        id (str):
        body (PortExpose):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | SandboxPortExposed]
     """


    kwargs = _get_kwargs(
        id=id,
body=body,

    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)

def sync(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    body: PortExpose,

) -> Problem | SandboxPortExposed | None:
    """ Expose a sandbox port

     Puts the port on https://<sandbox.ports.host_pattern>.<ui.forms.domains.base> (E2B's getHost) and
    answers once the router serves it: no deploy. Exposing an exposed port again changes its domain and
    access. Private (the default, sandbox.ports.visibility) needs the access token: header X-Kild-
    Access-Token, or open openUrl in a browser once. The route goes while the sandbox is paused and
    comes back on resume. At most sandbox.ports.max_per_sandbox. Needs the editor role.

    Args:
        id (str):
        body (PortExpose):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | SandboxPortExposed
     """


    return sync_detailed(
        id=id,
client=client,
body=body,

    ).parsed

async def asyncio_detailed(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    body: PortExpose,

) -> Response[Problem | SandboxPortExposed]:
    """ Expose a sandbox port

     Puts the port on https://<sandbox.ports.host_pattern>.<ui.forms.domains.base> (E2B's getHost) and
    answers once the router serves it: no deploy. Exposing an exposed port again changes its domain and
    access. Private (the default, sandbox.ports.visibility) needs the access token: header X-Kild-
    Access-Token, or open openUrl in a browser once. The route goes while the sandbox is paused and
    comes back on resume. At most sandbox.ports.max_per_sandbox. Needs the editor role.

    Args:
        id (str):
        body (PortExpose):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | SandboxPortExposed]
     """


    kwargs = _get_kwargs(
        id=id,
body=body,

    )

    response = await client.get_async_httpx_client().request(
        **kwargs
    )

    return _build_response(client=client, response=response)

async def asyncio(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    body: PortExpose,

) -> Problem | SandboxPortExposed | None:
    """ Expose a sandbox port

     Puts the port on https://<sandbox.ports.host_pattern>.<ui.forms.domains.base> (E2B's getHost) and
    answers once the router serves it: no deploy. Exposing an exposed port again changes its domain and
    access. Private (the default, sandbox.ports.visibility) needs the access token: header X-Kild-
    Access-Token, or open openUrl in a browser once. The route goes while the sandbox is paused and
    comes back on resume. At most sandbox.ports.max_per_sandbox. Needs the editor role.

    Args:
        id (str):
        body (PortExpose):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | SandboxPortExposed
     """


    return (await asyncio_detailed(
        id=id,
client=client,
body=body,

    )).parsed
