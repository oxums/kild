from enum import Enum

class SandboxState(str, Enum):
    CREATING = "creating"
    FAILED = "failed"
    PAUSED = "paused"
    PAUSING = "pausing"
    RESUMING = "resuming"
    RUNNING = "running"
    STOPPED = "stopped"

    def __str__(self) -> str:
        return str(self.value)
