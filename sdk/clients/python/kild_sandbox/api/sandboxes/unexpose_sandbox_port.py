from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ...client import AuthenticatedClient, Client
from ...types import Response, UNSET
from ... import errors

from ...models.problem import Problem
from typing import cast



def _get_kwargs(
    id: str,
    port: int,

) -> dict[str, Any]:
    

    

    

    _kwargs: dict[str, Any] = {
        "method": "delete",
        "url": "/v1/sandboxes/{id}/ports/{port}".format(id=quote(str(id), safe=""),port=quote(str(port), safe=""),),
    }


    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Any | Problem:
    if response.status_code == 204:
        response_204 = cast(Any, None)
        return response_204

    response_default = Problem.from_dict(response.json())



    return response_default



def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[Any | Problem]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    id: str,
    port: int,
    *,
    client: AuthenticatedClient | Client,

) -> Response[Any | Problem]:
    """ Stop exposing a sandbox port

     Takes it off its host (and custom domain) now. The app inside keeps running. Needs the editor role.

    Args:
        id (str):
        port (int):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Any | Problem]
     """


    kwargs = _get_kwargs(
        id=id,
port=port,

    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)

def sync(
    id: str,
    port: int,
    *,
    client: AuthenticatedClient | Client,

) -> Any | Problem | None:
    """ Stop exposing a sandbox port

     Takes it off its host (and custom domain) now. The app inside keeps running. Needs the editor role.

    Args:
        id (str):
        port (int):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Any | Problem
     """


    return sync_detailed(
        id=id,
port=port,
client=client,

    ).parsed

async def asyncio_detailed(
    id: str,
    port: int,
    *,
    client: AuthenticatedClient | Client,

) -> Response[Any | Problem]:
    """ Stop exposing a sandbox port

     Takes it off its host (and custom domain) now. The app inside keeps running. Needs the editor role.

    Args:
        id (str):
        port (int):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Any | Problem]
     """


    kwargs = _get_kwargs(
        id=id,
port=port,

    )

    response = await client.get_async_httpx_client().request(
        **kwargs
    )

    return _build_response(client=client, response=response)

async def asyncio(
    id: str,
    port: int,
    *,
    client: AuthenticatedClient | Client,

) -> Any | Problem | None:
    """ Stop exposing a sandbox port

     Takes it off its host (and custom domain) now. The app inside keeps running. Needs the editor role.

    Args:
        id (str):
        port (int):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Any | Problem
     """


    return (await asyncio_detailed(
        id=id,
port=port,
client=client,

    )).parsed
