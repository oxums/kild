from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ...client import AuthenticatedClient, Client
from ...types import Response, UNSET
from ... import errors

from ...models.file_entry import FileEntry
from ...models.problem import Problem
from ...types import UNSET, Unset
from typing import cast



def _get_kwargs(
    id: str,
    *,
    path: str | Unset = UNSET,
    replica: int | Unset = -1,

) -> dict[str, Any]:
    

    

    params: dict[str, Any] = {}

    params["path"] = path

    params["replica"] = replica


    params = {k: v for k, v in params.items() if v is not UNSET and v is not None}


    _kwargs: dict[str, Any] = {
        "method": "get",
        "url": "/v1/resources/{id}/fs/stat".format(id=quote(str(id), safe=""),),
        "params": params,
    }


    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> FileEntry | Problem:
    if response.status_code == 200:
        response_200 = FileEntry.from_dict(response.json())



        return response_200

    response_default = Problem.from_dict(response.json())



    return response_default



def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[FileEntry | Problem]:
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

) -> Response[FileEntry | Problem]:
    """ Describe one file or folder

     Follows symlinks.

    Args:
        id (str): Service or volume resource id.
        path (str | Unset): Absolute path inside the service's filesystem or the volume. Default
            /.
        replica (int | Unset): Replica index of a service (default: the first running one).
            Default: -1.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[FileEntry | Problem]
     """


    kwargs = _get_kwargs(
        id=id,
path=path,
replica=replica,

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

) -> FileEntry | Problem | None:
    """ Describe one file or folder

     Follows symlinks.

    Args:
        id (str): Service or volume resource id.
        path (str | Unset): Absolute path inside the service's filesystem or the volume. Default
            /.
        replica (int | Unset): Replica index of a service (default: the first running one).
            Default: -1.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        FileEntry | Problem
     """


    return sync_detailed(
        id=id,
client=client,
path=path,
replica=replica,

    ).parsed

async def asyncio_detailed(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    path: str | Unset = UNSET,
    replica: int | Unset = -1,

) -> Response[FileEntry | Problem]:
    """ Describe one file or folder

     Follows symlinks.

    Args:
        id (str): Service or volume resource id.
        path (str | Unset): Absolute path inside the service's filesystem or the volume. Default
            /.
        replica (int | Unset): Replica index of a service (default: the first running one).
            Default: -1.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[FileEntry | Problem]
     """


    kwargs = _get_kwargs(
        id=id,
path=path,
replica=replica,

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

) -> FileEntry | Problem | None:
    """ Describe one file or folder

     Follows symlinks.

    Args:
        id (str): Service or volume resource id.
        path (str | Unset): Absolute path inside the service's filesystem or the volume. Default
            /.
        replica (int | Unset): Replica index of a service (default: the first running one).
            Default: -1.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        FileEntry | Problem
     """


    return (await asyncio_detailed(
        id=id,
client=client,
path=path,
replica=replica,

    )).parsed
