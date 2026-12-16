from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ...client import AuthenticatedClient, Client
from ...types import Response, UNSET
from ... import errors

from ...types import File, FileTypes
from ...types import UNSET, Unset
from io import BytesIO



def _get_kwargs(
    id: str,
    *,
    path: str,
    replica: int | Unset = UNSET,
    inline: bool | Unset = UNSET,
    offset: int | Unset = UNSET,
    length: int | Unset = UNSET,

) -> dict[str, Any]:
    

    

    params: dict[str, Any] = {}

    params["path"] = path

    params["replica"] = replica

    params["inline"] = inline

    params["offset"] = offset

    params["length"] = length


    params = {k: v for k, v in params.items() if v is not UNSET and v is not None}


    _kwargs: dict[str, Any] = {
        "method": "get",
        "url": "/v1/resources/{id}/fs/download".format(id=quote(str(id), safe=""),),
        "params": params,
    }


    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> File | None:
    if response.status_code == 200:
        response_200 = File(
             payload = BytesIO(response.content)
        )



        return response_200

    if client.raise_on_unexpected_status:
        raise errors.UnexpectedStatus(response.status_code, response.content)
    else:
        return None


def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[File]:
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
    path: str,
    replica: int | Unset = UNSET,
    inline: bool | Unset = UNSET,
    offset: int | Unset = UNSET,
    length: int | Unset = UNSET,

) -> Response[File]:
    """ Download a file, or a folder as .tar.gz

     Streams the file. A folder streams as a gzipped tar (stops at files.archive.max_bytes / max_files
    and then ends with KILD-TRUNCATED.txt). `inline=true` is for previews (no attachment header).
    `offset` and `length` read part of a file. Every response carries a sandboxing Content-Security-
    Policy. A file mount holding a sealed secret needs the editor role.

    Args:
        id (str):
        path (str):
        replica (int | Unset):
        inline (bool | Unset):
        offset (int | Unset):
        length (int | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[File]
     """


    kwargs = _get_kwargs(
        id=id,
path=path,
replica=replica,
inline=inline,
offset=offset,
length=length,

    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)

def sync(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    path: str,
    replica: int | Unset = UNSET,
    inline: bool | Unset = UNSET,
    offset: int | Unset = UNSET,
    length: int | Unset = UNSET,

) -> File | None:
    """ Download a file, or a folder as .tar.gz

     Streams the file. A folder streams as a gzipped tar (stops at files.archive.max_bytes / max_files
    and then ends with KILD-TRUNCATED.txt). `inline=true` is for previews (no attachment header).
    `offset` and `length` read part of a file. Every response carries a sandboxing Content-Security-
    Policy. A file mount holding a sealed secret needs the editor role.

    Args:
        id (str):
        path (str):
        replica (int | Unset):
        inline (bool | Unset):
        offset (int | Unset):
        length (int | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        File
     """


    return sync_detailed(
        id=id,
client=client,
path=path,
replica=replica,
inline=inline,
offset=offset,
length=length,

    ).parsed

async def asyncio_detailed(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    path: str,
    replica: int | Unset = UNSET,
    inline: bool | Unset = UNSET,
    offset: int | Unset = UNSET,
    length: int | Unset = UNSET,

) -> Response[File]:
    """ Download a file, or a folder as .tar.gz

     Streams the file. A folder streams as a gzipped tar (stops at files.archive.max_bytes / max_files
    and then ends with KILD-TRUNCATED.txt). `inline=true` is for previews (no attachment header).
    `offset` and `length` read part of a file. Every response carries a sandboxing Content-Security-
    Policy. A file mount holding a sealed secret needs the editor role.

    Args:
        id (str):
        path (str):
        replica (int | Unset):
        inline (bool | Unset):
        offset (int | Unset):
        length (int | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[File]
     """


    kwargs = _get_kwargs(
        id=id,
path=path,
replica=replica,
inline=inline,
offset=offset,
length=length,

    )

    response = await client.get_async_httpx_client().request(
        **kwargs
    )

    return _build_response(client=client, response=response)

async def asyncio(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    path: str,
    replica: int | Unset = UNSET,
    inline: bool | Unset = UNSET,
    offset: int | Unset = UNSET,
    length: int | Unset = UNSET,

) -> File | None:
    """ Download a file, or a folder as .tar.gz

     Streams the file. A folder streams as a gzipped tar (stops at files.archive.max_bytes / max_files
    and then ends with KILD-TRUNCATED.txt). `inline=true` is for previews (no attachment header).
    `offset` and `length` read part of a file. Every response carries a sandboxing Content-Security-
    Policy. A file mount holding a sealed secret needs the editor role.

    Args:
        id (str):
        path (str):
        replica (int | Unset):
        inline (bool | Unset):
        offset (int | Unset):
        length (int | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        File
     """


    return (await asyncio_detailed(
        id=id,
client=client,
path=path,
replica=replica,
inline=inline,
offset=offset,
length=length,

    )).parsed
