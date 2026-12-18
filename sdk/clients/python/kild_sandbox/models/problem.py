from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset
from typing import cast

if TYPE_CHECKING:
  from ..models.conflict import Conflict
  from ..models.dependent import Dependent
  from ..models.error_detail import ErrorDetail





T = TypeVar("T", bound="Problem")



@_attrs_define
class Problem:
    """ 
        Attributes:
            code (str | Unset): Stable machine-readable error code, e.g. not_found, conflict, confirmation_required.
            conflicts (list[Conflict] | None | Unset): For changeset conflicts: each clashing JSON Pointer with base, head
                and mine values.
            dependents (list[Dependent] | None | Unset): For has_dependents: the resources that wait for the one being
                deleted (dependsOn).
            detail (str | Unset): A human-readable explanation specific to this occurrence of the problem.
            errors (list[ErrorDetail] | None | Unset): Optional list of individual error details
            instance (str | Unset): A URI reference that identifies the specific occurrence of the problem.
            retry_after_seconds (int | Unset): When to retry (also sent as Retry-After).
            status (int | Unset): HTTP status code
            title (str | Unset): A short, human-readable summary of the problem type. This value should not change between
                occurrences of the error.
            type_ (str | Unset): A URI reference to human-readable documentation for the error. Default: 'about:blank'.
     """

    code: str | Unset = UNSET
    conflicts: list[Conflict] | None | Unset = UNSET
    dependents: list[Dependent] | None | Unset = UNSET
    detail: str | Unset = UNSET
    errors: list[ErrorDetail] | None | Unset = UNSET
    instance: str | Unset = UNSET
    retry_after_seconds: int | Unset = UNSET
    status: int | Unset = UNSET
    title: str | Unset = UNSET
    type_: str | Unset = 'about:blank'





    def to_dict(self) -> dict[str, Any]:
        from ..models.conflict import Conflict
        from ..models.dependent import Dependent
        from ..models.error_detail import ErrorDetail
        code = self.code

        conflicts: list[dict[str, Any]] | None | Unset
        if isinstance(self.conflicts, Unset):
            conflicts = UNSET
        elif isinstance(self.conflicts, list):
            conflicts = []
            for conflicts_type_0_item_data in self.conflicts:
                conflicts_type_0_item = conflicts_type_0_item_data.to_dict()
                conflicts.append(conflicts_type_0_item)


        else:
            conflicts = self.conflicts

        dependents: list[dict[str, Any]] | None | Unset
        if isinstance(self.dependents, Unset):
            dependents = UNSET
        elif isinstance(self.dependents, list):
            dependents = []
            for dependents_type_0_item_data in self.dependents:
                dependents_type_0_item = dependents_type_0_item_data.to_dict()
                dependents.append(dependents_type_0_item)


        else:
            dependents = self.dependents

        detail = self.detail

        errors: list[dict[str, Any]] | None | Unset
        if isinstance(self.errors, Unset):
            errors = UNSET
        elif isinstance(self.errors, list):
            errors = []
            for errors_type_0_item_data in self.errors:
                errors_type_0_item = errors_type_0_item_data.to_dict()
                errors.append(errors_type_0_item)


        else:
            errors = self.errors

        instance = self.instance

        retry_after_seconds = self.retry_after_seconds

        status = self.status

        title = self.title

        type_ = self.type_


        field_dict: dict[str, Any] = {}

        field_dict.update({
        })
        if code is not UNSET:
            field_dict["code"] = code
        if conflicts is not UNSET:
            field_dict["conflicts"] = conflicts
        if dependents is not UNSET:
            field_dict["dependents"] = dependents
        if detail is not UNSET:
            field_dict["detail"] = detail
        if errors is not UNSET:
            field_dict["errors"] = errors
        if instance is not UNSET:
            field_dict["instance"] = instance
        if retry_after_seconds is not UNSET:
            field_dict["retryAfterSeconds"] = retry_after_seconds
        if status is not UNSET:
            field_dict["status"] = status
        if title is not UNSET:
            field_dict["title"] = title
        if type_ is not UNSET:
            field_dict["type"] = type_

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.conflict import Conflict
        from ..models.dependent import Dependent
        from ..models.error_detail import ErrorDetail
        d = dict(src_dict)
        code = d.pop("code", UNSET)

        def _parse_conflicts(data: object) -> list[Conflict] | None | Unset:
            if data is None:
                return data
            if isinstance(data, Unset):
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                conflicts_type_0 = []
                _conflicts_type_0 = data
                for conflicts_type_0_item_data in (_conflicts_type_0):
                    conflicts_type_0_item = Conflict.from_dict(conflicts_type_0_item_data)



                    conflicts_type_0.append(conflicts_type_0_item)

                return conflicts_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[Conflict] | None | Unset, data)

        conflicts = _parse_conflicts(d.pop("conflicts", UNSET))


        def _parse_dependents(data: object) -> list[Dependent] | None | Unset:
            if data is None:
                return data
            if isinstance(data, Unset):
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                dependents_type_0 = []
                _dependents_type_0 = data
                for dependents_type_0_item_data in (_dependents_type_0):
                    dependents_type_0_item = Dependent.from_dict(dependents_type_0_item_data)



                    dependents_type_0.append(dependents_type_0_item)

                return dependents_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[Dependent] | None | Unset, data)

        dependents = _parse_dependents(d.pop("dependents", UNSET))


        detail = d.pop("detail", UNSET)

        def _parse_errors(data: object) -> list[ErrorDetail] | None | Unset:
            if data is None:
                return data
            if isinstance(data, Unset):
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                errors_type_0 = []
                _errors_type_0 = data
                for errors_type_0_item_data in (_errors_type_0):
                    errors_type_0_item = ErrorDetail.from_dict(errors_type_0_item_data)



                    errors_type_0.append(errors_type_0_item)

                return errors_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[ErrorDetail] | None | Unset, data)

        errors = _parse_errors(d.pop("errors", UNSET))


        instance = d.pop("instance", UNSET)

        retry_after_seconds = d.pop("retryAfterSeconds", UNSET)

        status = d.pop("status", UNSET)

        title = d.pop("title", UNSET)

        type_ = d.pop("type", UNSET)

        problem = cls(
            code=code,
            conflicts=conflicts,
            dependents=dependents,
            detail=detail,
            errors=errors,
            instance=instance,
            retry_after_seconds=retry_after_seconds,
            status=status,
            title=title,
            type_=type_,
        )

        return problem

