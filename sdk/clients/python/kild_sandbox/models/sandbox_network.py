from enum import Enum

class SandboxNetwork(str, Enum):
    ISOLATED = "isolated"
    NONE = "none"
    PRIVATE = "private"

    def __str__(self) -> str:
        return str(self.value)
