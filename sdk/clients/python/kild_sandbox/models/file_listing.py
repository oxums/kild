from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from typing import cast

if TYPE_CHECKING:
  from ..models.file_entry import FileEntry
  from ..models.file_target_view import FileTargetView





T = TypeVar("T", bound="FileListing")



@_attrs_define
class FileListing:
    """ 
        Attributes:
            entries (list[FileEntry] | None):
            path (str):
            target (FileTargetView):
            truncated (bool): The folder has more entries than files.list_limit.
     """

    entries: list[FileEntry] | None
    path: str
    target: FileTargetView
    truncated: bool





    def to_dict(self) -> dict[str, Any]:
        from ..models.file_entry import FileEntry
        from ..models.file_target_view import FileTargetView
        entries: list[dict[str, Any]] | None
        if isinstance(self.entries, list):
            entries = []
            for entries_type_0_item_data in self.entries:
                entries_type_0_item = entries_type_0_item_data.to_dict()
                entries.append(entries_type_0_item)


        else:
            entries = self.entries

        path = self.path

        target = self.target.to_dict()

        truncated = self.truncated


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "entries": entries,
            "path": path,
            "target": target,
            "truncated": truncated,
        })

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.file_entry import FileEntry
        from ..models.file_target_view import FileTargetView
        d = dict(src_dict)
        def _parse_entries(data: object) -> list[FileEntry] | None:
            if data is None:
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                entries_type_0 = []
                _entries_type_0 = data
                for entries_type_0_item_data in (_entries_type_0):
                    entries_type_0_item = FileEntry.from_dict(entries_type_0_item_data)



                    entries_type_0.append(entries_type_0_item)

                return entries_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[FileEntry] | None, data)

        entries = _parse_entries(d.pop("entries"))


        path = d.pop("path")

        target = FileTargetView.from_dict(d.pop("target"))




        truncated = d.pop("truncated")

        file_listing = cls(
            entries=entries,
            path=path,
            target=target,
            truncated=truncated,
        )

        return file_listing

