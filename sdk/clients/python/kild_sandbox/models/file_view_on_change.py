from enum import Enum

class FileViewOnChange(str, Enum):
    COMMAND = "command"
    REDEPLOY = "redeploy"
    SIGNAL = "signal"

    def __str__(self) -> str:
        return str(self.value)
