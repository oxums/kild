from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset
from typing import cast

if TYPE_CHECKING:
  from ..models.sandbox_port import SandboxPort





T = TypeVar("T", bound="SandboxPortList")



@_attrs_define
class SandboxPortList:
    """ 
        Attributes:
            default_public (bool): sandbox.ports.visibility is public: a port exposed without public is public.
            items (list[SandboxPort] | None):
            max_ (int): sandbox.ports.max_per_sandbox.
            access_token (str | Unset): Private ports let in requests with this in the X-Kild-Access-Token header, or
                browsers that opened <url>?kild_token=<this> once (it sets a cookie).
     """

    default_public: bool
    items: list[SandboxPort] | None
    max_: int
    access_token: str | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        from ..models.sandbox_port import SandboxPort
        default_public = self.default_public

        items: list[dict[str, Any]] | None
        if isinstance(self.items, list):
            items = []
            for items_type_0_item_data in self.items:
                items_type_0_item = items_type_0_item_data.to_dict()
                items.append(items_type_0_item)


        else:
            items = self.items

        max_ = self.max_

        access_token = self.access_token


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "defaultPublic": default_public,
            "items": items,
            "max": max_,
        })
        if access_token is not UNSET:
            field_dict["accessToken"] = access_token

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.sandbox_port import SandboxPort
        d = dict(src_dict)
        default_public = d.pop("defaultPublic")

        def _parse_items(data: object) -> list[SandboxPort] | None:
            if data is None:
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                items_type_0 = []
                _items_type_0 = data
                for items_type_0_item_data in (_items_type_0):
                    items_type_0_item = SandboxPort.from_dict(items_type_0_item_data)



                    items_type_0.append(items_type_0_item)

                return items_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[SandboxPort] | None, data)

        items = _parse_items(d.pop("items"))


        max_ = d.pop("max")

        access_token = d.pop("accessToken", UNSET)

        sandbox_port_list = cls(
            default_public=default_public,
            items=items,
            max_=max_,
            access_token=access_token,
        )

        return sandbox_port_list

