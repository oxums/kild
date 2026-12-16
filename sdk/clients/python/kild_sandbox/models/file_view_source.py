from enum import Enum

class FileViewSource(str, Enum):
    SHARED = "shared"
    TEXT = "text"
    UPLOAD = "upload"
    VARIABLE = "variable"

    def __str__(self) -> str:
        return str(self.value)
