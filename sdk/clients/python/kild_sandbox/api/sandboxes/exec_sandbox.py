from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ...client import AuthenticatedClient, Client
from ...types import Response, UNSET
from ... import errors

from ...models.problem import Problem
from ...models.sandbox_exec import SandboxExec
from ...models.sandbox_exec_result import SandboxExecResult
from typing import cast



def _get_kwargs(
    id: str,
    *,
    body: SandboxExec,

) -> dict[str, Any]:
    headers: dict[str, Any] = {}


    

    

    _kwargs: dict[str, Any] = {
        "method": "post",
        "url": "/v1/sandboxes/{id}/exec".format(id=quote(str(id), safe=""),),
    }

    _kwargs["json"] = body.to_dict()


    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Problem | SandboxExecResult:
    if response.status_code == 200:
        response_200 = SandboxExecResult.from_dict(response.json())



        return response_200

    response_default = Problem.from_dict(response.json())



    return response_default



def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[Problem | SandboxExecResult]:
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
    body: SandboxExec,

) -> Response[Problem | SandboxExecResult]:
    """ Run a command

     Runs it to the end and answers its exit code, stdout and stderr (kept up to
    sandbox.exec.max_output_bytes). A non-zero exit code is a normal answer, not an error. For output as
    it happens use POST /v1/sandboxes/{id}/exec/stream; for an interactive terminal, GET
    /v1/sandboxes/{id}/terminal.

    Args:
        id (str):
        body (SandboxExec):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | SandboxExecResult]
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
    body: SandboxExec,

) -> Problem | SandboxExecResult | None:
    """ Run a command

     Runs it to the end and answers its exit code, stdout and stderr (kept up to
    sandbox.exec.max_output_bytes). A non-zero exit code is a normal answer, not an error. For output as
    it happens use POST /v1/sandboxes/{id}/exec/stream; for an interactive terminal, GET
    /v1/sandboxes/{id}/terminal.

    Args:
        id (str):
        body (SandboxExec):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | SandboxExecResult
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
    body: SandboxExec,

) -> Response[Problem | SandboxExecResult]:
    """ Run a command

     Runs it to the end and answers its exit code, stdout and stderr (kept up to
    sandbox.exec.max_output_bytes). A non-zero exit code is a normal answer, not an error. For output as
    it happens use POST /v1/sandboxes/{id}/exec/stream; for an interactive terminal, GET
    /v1/sandboxes/{id}/terminal.

    Args:
        id (str):
        body (SandboxExec):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | SandboxExecResult]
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
    body: SandboxExec,

) -> Problem | SandboxExecResult | None:
    """ Run a command

     Runs it to the end and answers its exit code, stdout and stderr (kept up to
    sandbox.exec.max_output_bytes). A non-zero exit code is a normal answer, not an error. For output as
    it happens use POST /v1/sandboxes/{id}/exec/stream; for an interactive terminal, GET
    /v1/sandboxes/{id}/terminal.

    Args:
        id (str):
        body (SandboxExec):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | SandboxExecResult
     """


    return (await asyncio_detailed(
        id=id,
client=client,
body=body,

    )).parsed
