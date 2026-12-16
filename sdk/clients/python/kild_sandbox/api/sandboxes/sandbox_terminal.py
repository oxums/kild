from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ...client import AuthenticatedClient, Client
from ...types import Response, UNSET
from ... import errors

from ...types import UNSET, Unset



def _get_kwargs(
    id: str,
    *,
    cols: int | Unset = UNSET,
    rows: int | Unset = UNSET,
    session: str | Unset = UNSET,
    offset: int | Unset = UNSET,

) -> dict[str, Any]:
    

    

    params: dict[str, Any] = {}

    params["cols"] = cols

    params["rows"] = rows

    params["session"] = session

    params["offset"] = offset


    params = {k: v for k, v in params.items() if v is not UNSET and v is not None}


    _kwargs: dict[str, Any] = {
        "method": "get",
        "url": "/v1/sandboxes/{id}/terminal".format(id=quote(str(id), safe=""),),
        "params": params,
    }


    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Any | None:
    if response.status_code == 101:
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
    cols: int | Unset = UNSET,
    rows: int | Unset = UNSET,
    session: str | Unset = UNSET,
    offset: int | Unset = UNSET,

) -> Response[Any]:
    """ Open a terminal in a sandbox (WebSocket)

     The same protocol as GET /v1/resources/{id}/shell (binary frames are terminal bytes; JSON control
    messages resize, ping, close; resume with session and offset). Needs the editor role and
    terminal.enabled.

    Args:
        id (str):
        cols (int | Unset):
        rows (int | Unset):
        session (str | Unset):
        offset (int | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Any]
     """


    kwargs = _get_kwargs(
        id=id,
cols=cols,
rows=rows,
session=session,
offset=offset,

    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)


async def asyncio_detailed(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    cols: int | Unset = UNSET,
    rows: int | Unset = UNSET,
    session: str | Unset = UNSET,
    offset: int | Unset = UNSET,

) -> Response[Any]:
    """ Open a terminal in a sandbox (WebSocket)

     The same protocol as GET /v1/resources/{id}/shell (binary frames are terminal bytes; JSON control
    messages resize, ping, close; resume with session and offset). Needs the editor role and
    terminal.enabled.

    Args:
        id (str):
        cols (int | Unset):
        rows (int | Unset):
        session (str | Unset):
        offset (int | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Any]
     """


    kwargs = _get_kwargs(
        id=id,
cols=cols,
rows=rows,
session=session,
offset=offset,

    )

    response = await client.get_async_httpx_client().request(
        **kwargs
    )

    return _build_response(client=client, response=response)

