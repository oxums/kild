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
    file: str,
    *,
    rendered: bool | Unset = UNSET,
    head: bool | Unset = UNSET,

) -> dict[str, Any]:
    

    

    params: dict[str, Any] = {}

    params["rendered"] = rendered

    params["head"] = head


    params = {k: v for k, v in params.items() if v is not UNSET and v is not None}


    _kwargs: dict[str, Any] = {
        "method": "get",
        "url": "/v1/resources/{id}/files/{file}/content".format(id=quote(str(id), safe=""),file=quote(str(file), safe=""),),
        "params": params,
    }


    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Problem | str:
    if response.status_code == 200:
        response_200 = cast(str, response.json())
        return response_200

    response_default = Problem.from_dict(response.json())



    return response_default



def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[Problem | str]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    id: str,
    file: str,
    *,
    client: AuthenticatedClient | Client,
    rendered: bool | Unset = UNSET,
    head: bool | Unset = UNSET,

) -> Response[Problem | str]:
    """ Download a mounted file

     The file's content as stored (or rendered=true: as a deployment would mount it now). Uses your draft
    unless head=true. A sealed (secret) file is decrypted only for members who may edit the environment;
    rendered output masks secret values.

    Args:
        id (str): Resource id.
        file (str): File id.
        rendered (bool | Unset): With ${{ }} references filled as a deployment would get them now
            (secrets masked).
        head (bool | Unset): Read the deployed revision, not your draft.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | str]
     """


    kwargs = _get_kwargs(
        id=id,
file=file,
rendered=rendered,
head=head,

    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)

def sync(
    id: str,
    file: str,
    *,
    client: AuthenticatedClient | Client,
    rendered: bool | Unset = UNSET,
    head: bool | Unset = UNSET,

) -> Problem | str | None:
    """ Download a mounted file

     The file's content as stored (or rendered=true: as a deployment would mount it now). Uses your draft
    unless head=true. A sealed (secret) file is decrypted only for members who may edit the environment;
    rendered output masks secret values.

    Args:
        id (str): Resource id.
        file (str): File id.
        rendered (bool | Unset): With ${{ }} references filled as a deployment would get them now
            (secrets masked).
        head (bool | Unset): Read the deployed revision, not your draft.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | str
     """


    return sync_detailed(
        id=id,
file=file,
client=client,
rendered=rendered,
head=head,

    ).parsed

async def asyncio_detailed(
    id: str,
    file: str,
    *,
    client: AuthenticatedClient | Client,
    rendered: bool | Unset = UNSET,
    head: bool | Unset = UNSET,

) -> Response[Problem | str]:
    """ Download a mounted file

     The file's content as stored (or rendered=true: as a deployment would mount it now). Uses your draft
    unless head=true. A sealed (secret) file is decrypted only for members who may edit the environment;
    rendered output masks secret values.

    Args:
        id (str): Resource id.
        file (str): File id.
        rendered (bool | Unset): With ${{ }} references filled as a deployment would get them now
            (secrets masked).
        head (bool | Unset): Read the deployed revision, not your draft.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | str]
     """


    kwargs = _get_kwargs(
        id=id,
file=file,
rendered=rendered,
head=head,

    )

    response = await client.get_async_httpx_client().request(
        **kwargs
    )

    return _build_response(client=client, response=response)

async def asyncio(
    id: str,
    file: str,
    *,
    client: AuthenticatedClient | Client,
    rendered: bool | Unset = UNSET,
    head: bool | Unset = UNSET,

) -> Problem | str | None:
    """ Download a mounted file

     The file's content as stored (or rendered=true: as a deployment would mount it now). Uses your draft
    unless head=true. A sealed (secret) file is decrypted only for members who may edit the environment;
    rendered output masks secret values.

    Args:
        id (str): Resource id.
        file (str): File id.
        rendered (bool | Unset): With ${{ }} references filled as a deployment would get them now
            (secrets masked).
        head (bool | Unset): Read the deployed revision, not your draft.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | str
     """


    return (await asyncio_detailed(
        id=id,
file=file,
client=client,
rendered=rendered,
head=head,

    )).parsed
