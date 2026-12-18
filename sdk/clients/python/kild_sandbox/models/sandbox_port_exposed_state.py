from enum import Enum

class SandboxPortExposedState(str, Enum):
    ERROR = "error"
    PAUSED = "paused"
    PROVISIONING = "provisioning"
    READY = "ready"

    def __str__(self) -> str:
        return str(self.value)
