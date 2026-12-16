from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ...client import AuthenticatedClient, Client
from ...types import Response, UNSET
from ... import errors

from ...models.file_view import FileView
from ...models.problem import Problem
from ...types import UNSET, Unset
from typing import cast



def _get_kwargs(
    id: str,
    *,
    head: bool | Unset = UNSET,

) -> dict[str, Any]:
    

    

    params: dict[str, Any] = {}

    params["head"] = head


    params = {k: v for k, v in params.items() if v is not UNSET and v is not None}


    _kwargs: dict[str, Any] = {
        "method": "get",
        "url": "/v1/resources/{id}/files".format(id=quote(str(id), safe=""),),
        "params": params,
    }


    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Problem | list[FileView] | None:
    if response.status_code == 200:
        def _parse_response_200(data: object) -> list[FileView] | None:
            if data is None:
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                response_200_type_0 = []
                _response_200_type_0 = data
                for response_200_type_0_item_data in (_response_200_type_0):
                    response_200_type_0_item = FileView.from_dict(response_200_type_0_item_data)



                    response_200_type_0.append(response_200_type_0_item)

                return response_200_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[FileView] | None, data)

        response_200 = _parse_response_200(response.json())

        return response_200

    response_default = Problem.from_dict(response.json())



    return response_default



def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[Problem | list[FileView] | None]:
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
    head: bool | Unset = UNSET,

) -> Response[Problem | list[FileView] | None]:
    """ List a service's file mounts

     The same entries as the environment view's resources[].files (content inlined up to
    ui.files.inline_max_bytes, secrets never). Uses your draft unless head=true.

    Args:
        id (str): Resource id.
        head (bool | Unset): List the deployed revision, not your draft.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | list[FileView] | None]
     """


    kwargs = _get_kwargs(
        id=id,
head=head,

    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)

def sync(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    head: bool | Unset = UNSET,

) -> Problem | list[FileView] | None | None:
    """ List a service's file mounts

     The same entries as the environment view's resources[].files (content inlined up to
    ui.files.inline_max_bytes, secrets never). Uses your draft unless head=true.

    Args:
        id (str): Resource id.
        head (bool | Unset): List the deployed revision, not your draft.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | list[FileView] | None
     """


    return sync_detailed(
        id=id,
client=client,
head=head,

    ).parsed

async def asyncio_detailed(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    head: bool | Unset = UNSET,

) -> Response[Problem | list[FileView] | None]:
    """ List a service's file mounts

     The same entries as the environment view's resources[].files (content inlined up to
    ui.files.inline_max_bytes, secrets never). Uses your draft unless head=true.

    Args:
        id (str): Resource id.
        head (bool | Unset): List the deployed revision, not your draft.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Problem | list[FileView] | None]
     """


    kwargs = _get_kwargs(
        id=id,
head=head,

    )

    response = await client.get_async_httpx_client().request(
        **kwargs
    )

    return _build_response(client=client, response=response)

async def asyncio(
    id: str,
    *,
    client: AuthenticatedClient | Client,
    head: bool | Unset = UNSET,

) -> Problem | list[FileView] | None | None:
    """ List a service's file mounts

     The same entries as the environment view's resources[].files (content inlined up to
    ui.files.inline_max_bytes, secrets never). Uses your draft unless head=true.

    Args:
        id (str): Resource id.
        head (bool | Unset): List the deployed revision, not your draft.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Problem | list[FileView] | None
     """


    return (await asyncio_detailed(
        id=id,
client=client,
head=head,

    )).parsed
