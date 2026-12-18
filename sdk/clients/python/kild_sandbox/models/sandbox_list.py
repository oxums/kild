from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from typing import cast

if TYPE_CHECKING:
  from ..models.defaults import Defaults
  from ..models.sandbox import Sandbox





T = TypeVar("T", bound="SandboxList")



@_attrs_define
class SandboxList:
    """ 
        Attributes:
            defaults (Defaults):
            items (list[Sandbox] | None):
     """

    defaults: Defaults
    items: list[Sandbox] | None





    def to_dict(self) -> dict[str, Any]:
        from ..models.defaults import Defaults
        from ..models.sandbox import Sandbox
        defaults = self.defaults.to_dict()

        items: list[dict[str, Any]] | None
        if isinstance(self.items, list):
            items = []
            for items_type_0_item_data in self.items:
                items_type_0_item = items_type_0_item_data.to_dict()
                items.append(items_type_0_item)


        else:
            items = self.items


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "defaults": defaults,
            "items": items,
        })

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.defaults import Defaults
        from ..models.sandbox import Sandbox
        d = dict(src_dict)
        defaults = Defaults.from_dict(d.pop("defaults"))




        def _parse_items(data: object) -> list[Sandbox] | None:
            if data is None:
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                items_type_0 = []
                _items_type_0 = data
                for items_type_0_item_data in (_items_type_0):
                    items_type_0_item = Sandbox.from_dict(items_type_0_item_data)



                    items_type_0.append(items_type_0_item)

                return items_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[Sandbox] | None, data)

        items = _parse_items(d.pop("items"))


        sandbox_list = cls(
            defaults=defaults,
            items=items,
        )

        return sandbox_list

