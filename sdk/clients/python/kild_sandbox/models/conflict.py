from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset






T = TypeVar("T", bound="Conflict")



@_attrs_define
class Conflict:
    """ 
        Attributes:
            base (Any):
            head (Any):
            mine (Any):
            path (str):
            resource_id (str | Unset):
     """

    base: Any
    head: Any
    mine: Any
    path: str
    resource_id: str | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        base = self.base

        head = self.head

        mine = self.mine

        path = self.path

        resource_id = self.resource_id


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "base": base,
            "head": head,
            "mine": mine,
            "path": path,
        })
        if resource_id is not UNSET:
            field_dict["resourceId"] = resource_id

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        base = d.pop("base")

        head = d.pop("head")

        mine = d.pop("mine")

        path = d.pop("path")

        resource_id = d.pop("resourceId", UNSET)

        conflict = cls(
            base=base,
            head=head,
            mine=mine,
            path=path,
            resource_id=resource_id,
        )

        return conflict

