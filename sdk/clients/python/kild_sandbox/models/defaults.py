from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from typing import cast

if TYPE_CHECKING:
  from ..models.image_preset import ImagePreset





T = TypeVar("T", bound="Defaults")



@_attrs_define
class Defaults:
    """ 
        Attributes:
            cpu (float):
            image (str):
            memory_bytes (int):
            more_presets (list[ImagePreset] | None): sandbox.image.more_presets: images listed under View other presets.
            network (str):
            presets (list[ImagePreset] | None): sandbox.image.presets: images offered in one click.
            timeout_seconds (int):
     """

    cpu: float
    image: str
    memory_bytes: int
    more_presets: list[ImagePreset] | None
    network: str
    presets: list[ImagePreset] | None
    timeout_seconds: int





    def to_dict(self) -> dict[str, Any]:
        from ..models.image_preset import ImagePreset
        cpu = self.cpu

        image = self.image

        memory_bytes = self.memory_bytes

        more_presets: list[dict[str, Any]] | None
        if isinstance(self.more_presets, list):
            more_presets = []
            for more_presets_type_0_item_data in self.more_presets:
                more_presets_type_0_item = more_presets_type_0_item_data.to_dict()
                more_presets.append(more_presets_type_0_item)


        else:
            more_presets = self.more_presets

        network = self.network

        presets: list[dict[str, Any]] | None
        if isinstance(self.presets, list):
            presets = []
            for presets_type_0_item_data in self.presets:
                presets_type_0_item = presets_type_0_item_data.to_dict()
                presets.append(presets_type_0_item)


        else:
            presets = self.presets

        timeout_seconds = self.timeout_seconds


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "cpu": cpu,
            "image": image,
            "memoryBytes": memory_bytes,
            "morePresets": more_presets,
            "network": network,
            "presets": presets,
            "timeoutSeconds": timeout_seconds,
        })

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.image_preset import ImagePreset
        d = dict(src_dict)
        cpu = d.pop("cpu")

        image = d.pop("image")

        memory_bytes = d.pop("memoryBytes")

        def _parse_more_presets(data: object) -> list[ImagePreset] | None:
            if data is None:
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                more_presets_type_0 = []
                _more_presets_type_0 = data
                for more_presets_type_0_item_data in (_more_presets_type_0):
                    more_presets_type_0_item = ImagePreset.from_dict(more_presets_type_0_item_data)



                    more_presets_type_0.append(more_presets_type_0_item)

                return more_presets_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[ImagePreset] | None, data)

        more_presets = _parse_more_presets(d.pop("morePresets"))


        network = d.pop("network")

        def _parse_presets(data: object) -> list[ImagePreset] | None:
            if data is None:
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                presets_type_0 = []
                _presets_type_0 = data
                for presets_type_0_item_data in (_presets_type_0):
                    presets_type_0_item = ImagePreset.from_dict(presets_type_0_item_data)



                    presets_type_0.append(presets_type_0_item)

                return presets_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[ImagePreset] | None, data)

        presets = _parse_presets(d.pop("presets"))


        timeout_seconds = d.pop("timeoutSeconds")

        defaults = cls(
            cpu=cpu,
            image=image,
            memory_bytes=memory_bytes,
            more_presets=more_presets,
            network=network,
            presets=presets,
            timeout_seconds=timeout_seconds,
        )

        return defaults

