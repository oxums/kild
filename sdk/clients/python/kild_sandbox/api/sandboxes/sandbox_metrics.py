from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ...client import AuthenticatedClient, Client
from ...types import Response, UNSET
from ... import errors

from ...models.problem import Problem
from ...models.sandbox_metrics import SandboxMetrics
from ...models.sandbox_metrics_range import SandboxMetricsRange
from ...types import UNSET, Unset
from typing import cast



def _get_kwargs(
    id: str,
    *,
    range_: SandboxMetricsRange | Unset = SandboxMetricsRange.VALUE_1,

) -> dict[str, Any]:
    

    

    params: dict[str, Any] = {}

    json_range_: str | Unset = UNSET
    if not isinstance(range_, Unset):
        json_range_ = range_.value

    params["range"] = json_range_


    params = {k: v for k, v in params.items() if v is not UNSET and v is not None}


    _kwargs: dict[str, Any] = {
        "method": "get",
        "url": "/v1/sandboxes/{id}/metrics".format(id=quote(str(id), safe=""),),
        "params": params,
    }


    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Problem | SandboxMetrics:
    if response.status_code == 200:
        response_200 = SandboxMetrics.from_dict(response.json())



        return response_200

    response_default = Problem.from_dict(response.json())



    return response_default



def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[Problem | SandboxMetrics]:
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
    range_: SandboxMetricsRange | Unset = SandboxMetricsRange.VALUE_1,

) -> Response[Problem | SandboxMetrics]:
    """ Metric history of a sandbox

     CPU, memory, network, disk I/O and processes, 120 points over the range, from the telemetry store.
    Live samples arrive every telemetry.collect.stats_interval on env.<id>.metrics (resource id: the
    sandbox id).

    Args:
        id (str):
        range_ (SandboxMetricsRange | Unset): How far back. Default: SandboxMetricsRange.VALUE_1.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | SandboxMetrics]
     """


    kwargs = _get_kwargs(
        id=id,
range_=range_,

    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)

def sync(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    range_: SandboxMetricsRange | Unset = SandboxMetricsRange.VALUE_1,

) -> Problem | SandboxMetrics | None:
    """ Metric history of a sandbox

     CPU, memory, network, disk I/O and processes, 120 points over the range, from the telemetry store.
    Live samples arrive every telemetry.collect.stats_interval on env.<id>.metrics (resource id: the
    sandbox id).

    Args:
        id (str):
        range_ (SandboxMetricsRange | Unset): How far back. Default: SandboxMetricsRange.VALUE_1.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | SandboxMetrics
     """


    return sync_detailed(
        id=id,
client=client,
range_=range_,

    ).parsed

async def asyncio_detailed(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    range_: SandboxMetricsRange | Unset = SandboxMetricsRange.VALUE_1,

) -> Response[Problem | SandboxMetrics]:
    """ Metric history of a sandbox

     CPU, memory, network, disk I/O and processes, 120 points over the range, from the telemetry store.
    Live samples arrive every telemetry.collect.stats_interval on env.<id>.metrics (resource id: the
    sandbox id).

    Args:
        id (str):
        range_ (SandboxMetricsRange | Unset): How far back. Default: SandboxMetricsRange.VALUE_1.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | SandboxMetrics]
     """


    kwargs = _get_kwargs(
        id=id,
range_=range_,

    )

    response = await client.get_async_httpx_client().request(
        **kwargs
    )

    return _build_response(client=client, response=response)

async def asyncio(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    range_: SandboxMetricsRange | Unset = SandboxMetricsRange.VALUE_1,

) -> Problem | SandboxMetrics | None:
    """ Metric history of a sandbox

     CPU, memory, network, disk I/O and processes, 120 points over the range, from the telemetry store.
    Live samples arrive every telemetry.collect.stats_interval on env.<id>.metrics (resource id: the
    sandbox id).

    Args:
        id (str):
        range_ (SandboxMetricsRange | Unset): How far back. Default: SandboxMetricsRange.VALUE_1.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | SandboxMetrics
     """


    return (await asyncio_detailed(
        id=id,
client=client,
range_=range_,

    )).parsed
