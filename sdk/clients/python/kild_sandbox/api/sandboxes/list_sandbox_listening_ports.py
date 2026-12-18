from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ...client import AuthenticatedClient, Client
from ...types import Response, UNSET
from ... import errors

from ...models.problem import Problem
from ...models.sandbox_listening import SandboxListening
from typing import cast



def _get_kwargs(
    id: str,

) -> dict[str, Any]:
    

    

    

    _kwargs: dict[str, Any] = {
        "method": "get",
        "url": "/v1/sandboxes/{id}/ports/listening".format(id=quote(str(id), safe=""),),
    }


    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Problem | SandboxListening:
    if response.status_code == 200:
        response_200 = SandboxListening.from_dict(response.json())



        return response_200

    response_default = Problem.from_dict(response.json())



    return response_default



def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[Problem | SandboxListening]:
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

) -> Response[Problem | SandboxListening]:
    """ List the ports listening inside a sandbox

     TCP ports something listens on (read from /proc/net/tcp and tcp6 with a command), whether only on
    loopback (the router cannot reach those) and whether they are exposed. The Ports tab suggests
    exposing them. Needs the editor role (it runs a command).

    Args:
        id (str): Object id.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | SandboxListening]
     """


    kwargs = _get_kwargs(
        id=id,

    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)

def sync(
    id: str,
    *,
    client: AuthenticatedClient | Client,

) -> Problem | SandboxListening | None:
    """ List the ports listening inside a sandbox

     TCP ports something listens on (read from /proc/net/tcp and tcp6 with a command), whether only on
    loopback (the router cannot reach those) and whether they are exposed. The Ports tab suggests
    exposing them. Needs the editor role (it runs a command).

    Args:
        id (str): Object id.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | SandboxListening
     """


    return sync_detailed(
        id=id,
client=client,

    ).parsed

async def asyncio_detailed(
    id: str,
    *,
    client: AuthenticatedClient | Client,

) -> Response[Problem | SandboxListening]:
    """ List the ports listening inside a sandbox

     TCP ports something listens on (read from /proc/net/tcp and tcp6 with a command), whether only on
    loopback (the router cannot reach those) and whether they are exposed. The Ports tab suggests
    exposing them. Needs the editor role (it runs a command).

    Args:
        id (str): Object id.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | SandboxListening]
     """


    kwargs = _get_kwargs(
        id=id,

    )

    response = await client.get_async_httpx_client().request(
        **kwargs
    )

    return _build_response(client=client, response=response)

async def asyncio(
    id: str,
    *,
    client: AuthenticatedClient | Client,

) -> Problem | SandboxListening | None:
    """ List the ports listening inside a sandbox

     TCP ports something listens on (read from /proc/net/tcp and tcp6 with a command), whether only on
    loopback (the router cannot reach those) and whether they are exposed. The Ports tab suggests
    exposing them. Needs the editor role (it runs a command).

    Args:
        id (str): Object id.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | SandboxListening
     """


    return (await asyncio_detailed(
        id=id,
client=client,

    )).parsed
