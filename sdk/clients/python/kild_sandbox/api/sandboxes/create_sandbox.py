from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ...client import AuthenticatedClient, Client
from ...types import Response, UNSET
from ... import errors

from ...models.create_sandbox_wait import CreateSandboxWait
from ...models.problem import Problem
from ...models.sandbox import Sandbox
from ...models.sandbox_create import SandboxCreate
from ...types import UNSET, Unset
from typing import cast



def _get_kwargs(
    id: str,
    *,
    body: SandboxCreate,
    wait: CreateSandboxWait | Unset = CreateSandboxWait.TRUE,

) -> dict[str, Any]:
    headers: dict[str, Any] = {}


    

    params: dict[str, Any] = {}

    json_wait: str | Unset = UNSET
    if not isinstance(wait, Unset):
        json_wait = wait.value

    params["wait"] = json_wait


    params = {k: v for k, v in params.items() if v is not UNSET and v is not None}


    _kwargs: dict[str, Any] = {
        "method": "post",
        "url": "/v1/environments/{id}/sandboxes".format(id=quote(str(id), safe=""),),
        "params": params,
    }

    _kwargs["json"] = body.to_dict()


    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Problem | Sandbox:
    if response.status_code == 201:
        response_201 = Sandbox.from_dict(response.json())



        return response_201

    response_default = Problem.from_dict(response.json())



    return response_default



def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[Problem | Sandbox]:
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
    body: SandboxCreate,
    wait: CreateSandboxWait | Unset = CreateSandboxWait.TRUE,

) -> Response[Problem | Sandbox]:
    """ Create a sandbox

     Starts an isolated machine from an image (default sandbox.image) or a snapshot, on the sandbox
    backend (sandbox.backend; c/gvisor). Needs the editor role. It lives until its timeout
    (sandbox.timeout), then sandbox.timeout_action pauses or deletes it; setTimeout moves it.

    Args:
        id (str):
        wait (CreateSandboxWait | Unset): true: answer once it runs (or failed to start). false:
            answer at once with state creating; follow sandbox.updated. Default:
            CreateSandboxWait.TRUE.
        body (SandboxCreate):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | Sandbox]
     """


    kwargs = _get_kwargs(
        id=id,
body=body,
wait=wait,

    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)

def sync(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    body: SandboxCreate,
    wait: CreateSandboxWait | Unset = CreateSandboxWait.TRUE,

) -> Problem | Sandbox | None:
    """ Create a sandbox

     Starts an isolated machine from an image (default sandbox.image) or a snapshot, on the sandbox
    backend (sandbox.backend; c/gvisor). Needs the editor role. It lives until its timeout
    (sandbox.timeout), then sandbox.timeout_action pauses or deletes it; setTimeout moves it.

    Args:
        id (str):
        wait (CreateSandboxWait | Unset): true: answer once it runs (or failed to start). false:
            answer at once with state creating; follow sandbox.updated. Default:
            CreateSandboxWait.TRUE.
        body (SandboxCreate):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | Sandbox
     """


    return sync_detailed(
        id=id,
client=client,
body=body,
wait=wait,

    ).parsed

async def asyncio_detailed(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    body: SandboxCreate,
    wait: CreateSandboxWait | Unset = CreateSandboxWait.TRUE,

) -> Response[Problem | Sandbox]:
    """ Create a sandbox

     Starts an isolated machine from an image (default sandbox.image) or a snapshot, on the sandbox
    backend (sandbox.backend; c/gvisor). Needs the editor role. It lives until its timeout
    (sandbox.timeout), then sandbox.timeout_action pauses or deletes it; setTimeout moves it.

    Args:
        id (str):
        wait (CreateSandboxWait | Unset): true: answer once it runs (or failed to start). false:
            answer at once with state creating; follow sandbox.updated. Default:
            CreateSandboxWait.TRUE.
        body (SandboxCreate):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | Sandbox]
     """


    kwargs = _get_kwargs(
        id=id,
body=body,
wait=wait,

    )

    response = await client.get_async_httpx_client().request(
        **kwargs
    )

    return _build_response(client=client, response=response)

async def asyncio(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    body: SandboxCreate,
    wait: CreateSandboxWait | Unset = CreateSandboxWait.TRUE,

) -> Problem | Sandbox | None:
    """ Create a sandbox

     Starts an isolated machine from an image (default sandbox.image) or a snapshot, on the sandbox
    backend (sandbox.backend; c/gvisor). Needs the editor role. It lives until its timeout
    (sandbox.timeout), then sandbox.timeout_action pauses or deletes it; setTimeout moves it.

    Args:
        id (str):
        wait (CreateSandboxWait | Unset): true: answer once it runs (or failed to start). false:
            answer at once with state creating; follow sandbox.updated. Default:
            CreateSandboxWait.TRUE.
        body (SandboxCreate):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | Sandbox
     """


    return (await asyncio_detailed(
        id=id,
client=client,
body=body,
wait=wait,

    )).parsed
