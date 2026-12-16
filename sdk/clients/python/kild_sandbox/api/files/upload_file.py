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
    body: File | Unset = UNSET,
    path: str,
    replica: int | Unset = UNSET,
    offset: int | Unset = UNSET,
    overwrite: bool | Unset = UNSET,
    expect_modified_ms: int | Unset = UNSET,

) -> dict[str, Any]:
    headers: dict[str, Any] = {}


    

    params: dict[str, Any] = {}

    params["path"] = path

    params["replica"] = replica

    params["offset"] = offset

    params["overwrite"] = overwrite

    params["expectModifiedMs"] = expect_modified_ms


    params = {k: v for k, v in params.items() if v is not UNSET and v is not None}


    _kwargs: dict[str, Any] = {
        "method": "put",
        "url": "/v1/resources/{id}/fs/upload".format(id=quote(str(id), safe=""),),
        "params": params,
    }

    if not isinstance(body, Unset):
        _kwargs["content"] = body.payload

    headers["Content-Type"] = "application/octet-stream"

    _kwargs["headers"] = headers
    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Any | None:
    if response.status_code == 200:
        return None

    if client.raise_on_unexpected_status:
        raise errors.UnexpectedStatus(response.status_code, response.content)
    else:
        return None


def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[Any]:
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
    body: File | Unset = UNSET,
    path: str,
    replica: int | Unset = UNSET,
    offset: int | Unset = UNSET,
    overwrite: bool | Unset = UNSET,
    expect_modified_ms: int | Unset = UNSET,

) -> Response[Any]:
    """ Upload a file (the request body), in one go or in chunks

     Writes the body to path (needs the editor role; files.max_upload_bytes caps the whole file).
    `offset=0` (default) creates or replaces the file; without `overwrite=true` an existing file is a
    409. Big files go in chunks: send the next chunk with `offset` = the bytes written so far; a
    mismatch is a 409 whose Upload-Offset header says where to resume. `expectModifiedMs` (the editor's
    save) refuses with 412 when the file changed since it was read. Answers the file's new entry.

    Args:
        id (str):
        path (str):
        replica (int | Unset):
        offset (int | Unset):
        overwrite (bool | Unset):
        expect_modified_ms (int | Unset):
        body (File | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Any]
     """


    kwargs = _get_kwargs(
        id=id,
body=body,
path=path,
replica=replica,
offset=offset,
overwrite=overwrite,
expect_modified_ms=expect_modified_ms,

    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)


async def asyncio_detailed(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    body: File | Unset = UNSET,
    path: str,
    replica: int | Unset = UNSET,
    offset: int | Unset = UNSET,
    overwrite: bool | Unset = UNSET,
    expect_modified_ms: int | Unset = UNSET,

) -> Response[Any]:
    """ Upload a file (the request body), in one go or in chunks

     Writes the body to path (needs the editor role; files.max_upload_bytes caps the whole file).
    `offset=0` (default) creates or replaces the file; without `overwrite=true` an existing file is a
    409. Big files go in chunks: send the next chunk with `offset` = the bytes written so far; a
    mismatch is a 409 whose Upload-Offset header says where to resume. `expectModifiedMs` (the editor's
    save) refuses with 412 when the file changed since it was read. Answers the file's new entry.

    Args:
        id (str):
        path (str):
        replica (int | Unset):
        offset (int | Unset):
        overwrite (bool | Unset):
        expect_modified_ms (int | Unset):
        body (File | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Any]
     """


    kwargs = _get_kwargs(
        id=id,
body=body,
path=path,
replica=replica,
offset=offset,
overwrite=overwrite,
expect_modified_ms=expect_modified_ms,

    )

    response = await client.get_async_httpx_client().request(
        **kwargs
    )

    return _build_response(client=client, response=response)

