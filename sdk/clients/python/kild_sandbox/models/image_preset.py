from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset







T = TypeVar("T", bound="ImagePreset")



@_attrs_define
class ImagePreset:
    """ 
        Attributes:
            image (str):
            name (str):
     """

    image: str
    name: str





    def to_dict(self) -> dict[str, Any]:
        image = self.image

        name = self.name


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "image": image,
            "name": name,
        })

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        image = d.pop("image")

        name = d.pop("name")

        image_preset = cls(
            image=image,
            name=name,
        )

        return image_preset

