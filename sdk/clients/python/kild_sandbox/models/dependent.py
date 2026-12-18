from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset
from typing import cast

if TYPE_CHECKING:
  from ..models.icon import Icon





T = TypeVar("T", bound="Dependent")



@_attrs_define
class Dependent:
    """ 
        Attributes:
            id (str):
            kind (str):
            name (str):
            condition (str | Unset): What it waits for: started, healthy or completed (empty: healthy).
            icon (Icon | Unset):
     """

    id: str
    kind: str
    name: str
    condition: str | Unset = UNSET
    icon: Icon | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        from ..models.icon import Icon
        id = self.id

        kind = self.kind

        name = self.name

        condition = self.condition

        icon: dict[str, Any] | Unset = UNSET
        if not isinstance(self.icon, Unset):
            icon = self.icon.to_dict()


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "id": id,
            "kind": kind,
            "name": name,
        })
        if condition is not UNSET:
            field_dict["condition"] = condition
        if icon is not UNSET:
            field_dict["icon"] = icon

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.icon import Icon
        d = dict(src_dict)
        id = d.pop("id")

        kind = d.pop("kind")

        name = d.pop("name")

        condition = d.pop("condition", UNSET)

        _icon = d.pop("icon", UNSET)
        icon: Icon | Unset
        if isinstance(_icon,  Unset):
            icon = UNSET
        else:
            icon = Icon.from_dict(_icon)




        dependent = cls(
            id=id,
            kind=kind,
            name=name,
            condition=condition,
            icon=icon,
        )

        return dependent

