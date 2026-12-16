from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ...client import AuthenticatedClient, Client
from ...types import Response, UNSET
from ... import errors

from ...models.problem import Problem
from ...types import UNSET, Unset
from typing import cast



def _get_kwargs(
    id: str,
    *,
    path: str | Unset = UNSET,
    replica: int | Unset = -1,
    recursive: bool | Unset = UNSET,
    confirm: bool | Unset = UNSET,

) -> dict[str, Any]:
    

    

    params: dict[str, Any] = {}

    params["path"] = path

    params["replica"] = replica

    params["recursive"] = recursive

    params["confirm"] = confirm


    params = {k: v for k, v in params.items() if v is not UNSET and v is not None}


    _kwargs: dict[str, Any] = {
        "method": "delete",
        "url": "/v1/resources/{id}/fs".format(id=quote(str(id), safe=""),),
        "params": params,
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
    *,
    client: AuthenticatedClient | Client,
    path: str | Unset = UNSET,
    replica: int | Unset = -1,
    recursive: bool | Unset = UNSET,
    confirm: bool | Unset = UNSET,

) -> Response[Any | Problem]:
    """ Delete a file or folder

     Cannot be undone. Needs confirm=true (428 without), and recursive=true for a folder that is not
    empty.

    Args:
        id (str): Service or volume resource id.
        path (str | Unset): Absolute path inside the service's filesystem or the volume. Default
            /.
        replica (int | Unset): Replica index of a service (default: the first running one).
            Default: -1.
        recursive (bool | Unset): Delete a folder with everything in it.
        confirm (bool | Unset): Required: deleting cannot be undone.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Any | Problem]
     """


    kwargs = _get_kwargs(
        id=id,
path=path,
replica=replica,
recursive=recursive,
confirm=confirm,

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
    recursive: bool | Unset = UNSET,
    confirm: bool | Unset = UNSET,

) -> Any | Problem | None:
    """ Delete a file or folder

     Cannot be undone. Needs confirm=true (428 without), and recursive=true for a folder that is not
    empty.

    Args:
        id (str): Service or volume resource id.
        path (str | Unset): Absolute path inside the service's filesystem or the volume. Default
            /.
        replica (int | Unset): Replica index of a service (default: the first running one).
            Default: -1.
        recursive (bool | Unset): Delete a folder with everything in it.
        confirm (bool | Unset): Required: deleting cannot be undone.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Any | Problem
     """


    return sync_detailed(
        id=id,
client=client,
path=path,
replica=replica,
recursive=recursive,
confirm=confirm,

    ).parsed

async def asyncio_detailed(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    path: str | Unset = UNSET,
    replica: int | Unset = -1,
    recursive: bool | Unset = UNSET,
    confirm: bool | Unset = UNSET,

) -> Response[Any | Problem]:
    """ Delete a file or folder

     Cannot be undone. Needs confirm=true (428 without), and recursive=true for a folder that is not
    empty.

    Args:
        id (str): Service or volume resource id.
        path (str | Unset): Absolute path inside the service's filesystem or the volume. Default
            /.
        replica (int | Unset): Replica index of a service (default: the first running one).
            Default: -1.
        recursive (bool | Unset): Delete a folder with everything in it.
        confirm (bool | Unset): Required: deleting cannot be undone.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Any | Problem]
     """


    kwargs = _get_kwargs(
        id=id,
path=path,
replica=replica,
recursive=recursive,
confirm=confirm,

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
    recursive: bool | Unset = UNSET,
    confirm: bool | Unset = UNSET,

) -> Any | Problem | None:
    """ Delete a file or folder

     Cannot be undone. Needs confirm=true (428 without), and recursive=true for a folder that is not
    empty.

    Args:
        id (str): Service or volume resource id.
        path (str | Unset): Absolute path inside the service's filesystem or the volume. Default
            /.
        replica (int | Unset): Replica index of a service (default: the first running one).
            Default: -1.
        recursive (bool | Unset): Delete a folder with everything in it.
        confirm (bool | Unset): Required: deleting cannot be undone.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Any | Problem
     """


    return (await asyncio_detailed(
        id=id,
client=client,
path=path,
replica=replica,
recursive=recursive,
confirm=confirm,

    )).parsed
