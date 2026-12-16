from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..models.file_view_on_change import FileViewOnChange
from ..models.file_view_source import FileViewSource
from ..types import UNSET, Unset






T = TypeVar("T", bound="FileView")



@_attrs_define
class FileView:
    """ 
        Attributes:
            binary (bool):
            id (str):
            mode (str): Octal, e.g. 0444.
            name (str): The file name (the path's last element).
            on_change (FileViewOnChange): What a content change does (P2b live reload).
            path (str):
            sealed (bool):
            size_bytes (int): The stored content's size (a variable's: unknown until deploy, 0; a secret's: 0, not
                revealed).
            source (FileViewSource):
            template (bool):
            content (str | Unset): Text content when small enough (ui.files.inline_max_bytes) and not sealed or binary; else
                fetch get-file-content.
            reload_command (str | Unset):
            reload_signal (str | Unset):
            shared (str | Unset):
            variable (str | Unset):
     """

    binary: bool
    id: str
    mode: str
    name: str
    on_change: FileViewOnChange
    path: str
    sealed: bool
    size_bytes: int
    source: FileViewSource
    template: bool
    content: str | Unset = UNSET
    reload_command: str | Unset = UNSET
    reload_signal: str | Unset = UNSET
    shared: str | Unset = UNSET
    variable: str | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        binary = self.binary

        id = self.id

        mode = self.mode

        name = self.name

        on_change = self.on_change.value

        path = self.path

        sealed = self.sealed

        size_bytes = self.size_bytes

        source = self.source.value

        template = self.template

        content = self.content

        reload_command = self.reload_command

        reload_signal = self.reload_signal

        shared = self.shared

        variable = self.variable


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "binary": binary,
            "id": id,
            "mode": mode,
            "name": name,
            "onChange": on_change,
            "path": path,
            "sealed": sealed,
            "sizeBytes": size_bytes,
            "source": source,
            "template": template,
        })
        if content is not UNSET:
            field_dict["content"] = content
        if reload_command is not UNSET:
            field_dict["reloadCommand"] = reload_command
        if reload_signal is not UNSET:
            field_dict["reloadSignal"] = reload_signal
        if shared is not UNSET:
            field_dict["shared"] = shared
        if variable is not UNSET:
            field_dict["variable"] = variable

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        binary = d.pop("binary")

        id = d.pop("id")

        mode = d.pop("mode")

        name = d.pop("name")

        on_change = FileViewOnChange(d.pop("onChange"))




        path = d.pop("path")

        sealed = d.pop("sealed")

        size_bytes = d.pop("sizeBytes")

        source = FileViewSource(d.pop("source"))




        template = d.pop("template")

        content = d.pop("content", UNSET)

        reload_command = d.pop("reloadCommand", UNSET)

        reload_signal = d.pop("reloadSignal", UNSET)

        shared = d.pop("shared", UNSET)

        variable = d.pop("variable", UNSET)

        file_view = cls(
            binary=binary,
            id=id,
            mode=mode,
            name=name,
            on_change=on_change,
            path=path,
            sealed=sealed,
            size_bytes=size_bytes,
            source=source,
            template=template,
            content=content,
            reload_command=reload_command,
            reload_signal=reload_signal,
            shared=shared,
            variable=variable,
        )

        return file_view

