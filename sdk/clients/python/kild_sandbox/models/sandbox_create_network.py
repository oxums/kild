from enum import Enum

class SandboxCreateNetwork(str, Enum):
    ISOLATED = "isolated"
    NONE = "none"
    PRIVATE = "private"
    VALUE_3 = ""

    def __str__(self) -> str:
        return str(self.value)
