from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset






T = TypeVar("T", bound="Icon")



@_attrs_define
class Icon:
    """ 
        Attributes:
            color (str | Unset):
            kind (str | Unset):
            value (str | Unset):
     """

    color: str | Unset = UNSET
    kind: str | Unset = UNSET
    value: str | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        color = self.color

        kind = self.kind

        value = self.value


        field_dict: dict[str, Any] = {}

        field_dict.update({
        })
        if color is not UNSET:
            field_dict["color"] = color
        if kind is not UNSET:
            field_dict["kind"] = kind
        if value is not UNSET:
            field_dict["value"] = value

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        color = d.pop("color", UNSET)

        kind = d.pop("kind", UNSET)

        value = d.pop("value", UNSET)

        icon = cls(
            color=color,
            kind=kind,
            value=value,
        )

        return icon

