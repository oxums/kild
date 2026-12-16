from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset






T = TypeVar("T", bound="TimeoutInBody")



@_attrs_define
class TimeoutInBody:
    """ 
        Attributes:
            timeout_seconds (int | Unset): From now. 0: sandbox.timeout.
     """

    timeout_seconds: int | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        timeout_seconds = self.timeout_seconds


        field_dict: dict[str, Any] = {}

        field_dict.update({
        })
        if timeout_seconds is not UNSET:
            field_dict["timeoutSeconds"] = timeout_seconds

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        timeout_seconds = d.pop("timeoutSeconds", UNSET)

        timeout_in_body = cls(
            timeout_seconds=timeout_seconds,
        )

        return timeout_in_body

