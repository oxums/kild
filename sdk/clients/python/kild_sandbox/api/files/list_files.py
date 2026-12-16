from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ...client import AuthenticatedClient, Client
from ...types import Response, UNSET
from ... import errors

from ...models.file_listing import FileListing
from ...models.problem import Problem
from ...types import UNSET, Unset
from typing import cast



def _get_kwargs(
    id: str,
    *,
    path: str | Unset = UNSET,
    replica: int | Unset = -1,
    limit: int | Unset = UNSET,

) -> dict[str, Any]:
    

    

    params: dict[str, Any] = {}

    params["path"] = path

    params["replica"] = replica

    params["limit"] = limit


    params = {k: v for k, v in params.items() if v is not UNSET and v is not None}


    _kwargs: dict[str, Any] = {
        "method": "get",
        "url": "/v1/resources/{id}/fs".format(id=quote(str(id), safe=""),),
        "params": params,
    }


    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> FileListing | Problem:
    if response.status_code == 200:
        response_200 = FileListing.from_dict(response.json())



        return response_200

    response_default = Problem.from_dict(response.json())



    return response_default



def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[FileListing | Problem]:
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
    path: str | Unset = UNSET,
    replica: int | Unset = -1,
    limit: int | Unset = UNSET,

) -> Response[FileListing | Problem]:
    """ List a folder of a service or volume

     A running service's filesystem as its process sees it (volumes and file mounts included), or a
    volume's contents, attached or not. Needs the deployer role to read and the editor role to write.
    Entries are sorted by name; `persistent` marks what survives a redeploy.

    Args:
        id (str): Service or volume resource id.
        path (str | Unset): Absolute path inside the service's filesystem or the volume. Default
            /.
        replica (int | Unset): Replica index of a service (default: the first running one).
            Default: -1.
        limit (int | Unset): At most this many entries (capped by files.list_limit).

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[FileListing | Problem]
     """


    kwargs = _get_kwargs(
        id=id,
path=path,
replica=replica,
limit=limit,

    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)

def sync(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    path: str | Unset = UNSET,
    replica: int | Unset = -1,
    limit: int | Unset = UNSET,

) -> FileListing | Problem | None:
    """ List a folder of a service or volume

     A running service's filesystem as its process sees it (volumes and file mounts included), or a
    volume's contents, attached or not. Needs the deployer role to read and the editor role to write.
    Entries are sorted by name; `persistent` marks what survives a redeploy.

    Args:
        id (str): Service or volume resource id.
        path (str | Unset): Absolute path inside the service's filesystem or the volume. Default
            /.
        replica (int | Unset): Replica index of a service (default: the first running one).
            Default: -1.
        limit (int | Unset): At most this many entries (capped by files.list_limit).

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        FileListing | Problem
     """


    return sync_detailed(
        id=id,
client=client,
path=path,
replica=replica,
limit=limit,

    ).parsed

async def asyncio_detailed(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    path: str | Unset = UNSET,
    replica: int | Unset = -1,
    limit: int | Unset = UNSET,

) -> Response[FileListing | Problem]:
    """ List a folder of a service or volume

     A running service's filesystem as its process sees it (volumes and file mounts included), or a
    volume's contents, attached or not. Needs the deployer role to read and the editor role to write.
    Entries are sorted by name; `persistent` marks what survives a redeploy.

    Args:
        id (str): Service or volume resource id.
        path (str | Unset): Absolute path inside the service's filesystem or the volume. Default
            /.
        replica (int | Unset): Replica index of a service (default: the first running one).
            Default: -1.
        limit (int | Unset): At most this many entries (capped by files.list_limit).

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[FileListing | Problem]
     """


    kwargs = _get_kwargs(
        id=id,
path=path,
replica=replica,
limit=limit,

    )

    response = await client.get_async_httpx_client().request(
        **kwargs
    )

    return _build_response(client=client, response=response)

async def asyncio(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    path: str | Unset = UNSET,
    replica: int | Unset = -1,
    limit: int | Unset = UNSET,

) -> FileListing | Problem | None:
    """ List a folder of a service or volume

     A running service's filesystem as its process sees it (volumes and file mounts included), or a
    volume's contents, attached or not. Needs the deployer role to read and the editor role to write.
    Entries are sorted by name; `persistent` marks what survives a redeploy.

    Args:
        id (str): Service or volume resource id.
        path (str | Unset): Absolute path inside the service's filesystem or the volume. Default
            /.
        replica (int | Unset): Replica index of a service (default: the first running one).
            Default: -1.
        limit (int | Unset): At most this many entries (capped by files.list_limit).

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        FileListing | Problem
     """


    return (await asyncio_detailed(
        id=id,
client=client,
path=path,
replica=replica,
limit=limit,

    )).parsed
