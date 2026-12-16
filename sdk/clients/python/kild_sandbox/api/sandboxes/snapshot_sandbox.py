from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ...client import AuthenticatedClient, Client
from ...types import Response, UNSET
from ... import errors

from ...models.problem import Problem
from ...models.sandbox_snapshot import SandboxSnapshot
from ...models.snap_in_body import SnapInBody
from typing import cast



def _get_kwargs(
    id: str,
    *,
    body: SnapInBody,

) -> dict[str, Any]:
    headers: dict[str, Any] = {}


    

    

    _kwargs: dict[str, Any] = {
        "method": "post",
        "url": "/v1/sandboxes/{id}/snapshots".format(id=quote(str(id), safe=""),),
    }

    _kwargs["json"] = body.to_dict()


    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Problem | SandboxSnapshot:
    if response.status_code == 201:
        response_201 = SandboxSnapshot.from_dict(response.json())



        return response_201

    response_default = Problem.from_dict(response.json())



    return response_default



def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[Problem | SandboxSnapshot]:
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
    body: SnapInBody,

) -> Response[Problem | SandboxSnapshot]:
    """ Snapshot a sandbox

     Saves its memory and files while it keeps running. Create a sandbox with `snapshot` to start from
    it. At most sandbox.snapshots.max_per_environment per environment.

    Args:
        id (str):
        body (SnapInBody):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | SandboxSnapshot]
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
    body: SnapInBody,

) -> Problem | SandboxSnapshot | None:
    """ Snapshot a sandbox

     Saves its memory and files while it keeps running. Create a sandbox with `snapshot` to start from
    it. At most sandbox.snapshots.max_per_environment per environment.

    Args:
        id (str):
        body (SnapInBody):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | SandboxSnapshot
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
    body: SnapInBody,

) -> Response[Problem | SandboxSnapshot]:
    """ Snapshot a sandbox

     Saves its memory and files while it keeps running. Create a sandbox with `snapshot` to start from
    it. At most sandbox.snapshots.max_per_environment per environment.

    Args:
        id (str):
        body (SnapInBody):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | SandboxSnapshot]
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
    body: SnapInBody,

) -> Problem | SandboxSnapshot | None:
    """ Snapshot a sandbox

     Saves its memory and files while it keeps running. Create a sandbox with `snapshot` to start from
    it. At most sandbox.snapshots.max_per_environment per environment.

    Args:
        id (str):
        body (SnapInBody):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | SandboxSnapshot
     """


    return (await asyncio_detailed(
        id=id,
client=client,
body=body,

    )).parsed
