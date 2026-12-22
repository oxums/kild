"""What hypercorn 0.18 needs before one connection can carry every call of the host.

- A handler that does not read its messages stopped the whole connection, health too: received bytes now wait
  in the stream's own queue, and the caller may send more only when the handler has taken half a window.
- A message that arrives after its call was answered (an early error) ended the connection with a KeyError.
- An answer that nobody reads grew in memory without an end, and a call that was cut left its handler waiting.
- A header that HTTP/2 does not allow, like "Bearer " with its space, ended the connection too: it is a wrong token.
"""

from contextlib import suppress
from sys import maxsize
from typing import Any

import hypercorn.protocol
import hypercorn.protocol.h2
from h2.events import DataReceived, Event, RequestReceived
from h2.exceptions import ProtocolError
from hypercorn.config import Config
from hypercorn.protocol.events import Body
from hypercorn.protocol.h2 import BUFFER_HIGH_WATER, BUFFER_LOW_WATER, BufferCompleteError, H2Protocol, StreamBuffer

CONSUMED = "kild.consumed"  # in the ASGI scope's state: tells the stream how many bytes the handler took


class _Buffer(StreamBuffer):
    """What a call still has to send. hypercorn's lets the handler go on whenever little was sent, also when little could be."""

    async def push(self, data: bytes) -> None:
        if self._complete:
            raise BufferCompleteError
        self.buffer.extend(data)
        await self._is_empty.clear()
        while len(self.buffer) >= BUFFER_HIGH_WATER:  # close empties it
            await self._paused.clear()
            await self._paused.wait()

    async def pop(self, max_length: int) -> bytes:
        data = bytes(self.buffer[:max_length])
        del self.buffer[:max_length]
        if len(self.buffer) < BUFFER_LOW_WATER:
            await self._paused.set()
        if not self.buffer:
            await self._is_empty.set()
        return data


class _H2(H2Protocol):
    def __init__(self, *args: Any, **kwargs: Any) -> None:
        super().__init__(*args, **kwargs)
        self.connection.config.validate_inbound_headers = False

    async def _create_stream(self, request: RequestReceived) -> None:
        waiting = 0

        async def consumed(size: int) -> None:
            nonlocal waiting
            waiting += size
            if waiting >= self.connection.local_settings.initial_window_size // 2:
                with suppress(KeyError, ProtocolError):  # the stream is over
                    self.connection.increment_flow_control_window(waiting, request.stream_id)
                waiting = 0
                await self._flush()

        self.connection_state[CONSUMED] = consumed  # copied into the scope by HTTPStream
        await super()._create_stream(request)

    async def _handle_events(self, events: list[Event]) -> None:
        for event in events:
            if not isinstance(event, DataReceived):
                await super()._handle_events([event])
                continue
            if event.flow_controlled_length:
                self.connection.increment_flow_control_window(event.flow_controlled_length)  # the connection's: it never waits for a handler
            if stream := self.streams.get(event.stream_id):
                await stream.handle(Body(stream_id=event.stream_id, data=event.data))
        await self._flush()

    async def _close_stream(self, stream_id: int) -> None:
        if buffer := self.stream_buffers.get(stream_id):
            await buffer.close()  # whoever waits to send into it goes on
        await super()._close_stream(stream_id)


hypercorn.protocol.H2Protocol = _H2  # type: ignore[attr-defined]
hypercorn.protocol.h2.StreamBuffer = _Buffer  # type: ignore[misc]


def config(grace: float) -> Config:
    c = Config()
    c.errorlog = None  # what matters of it is logged by the caller
    c.max_app_queue_size = 0  # no limit: the stream's window is one
    c.h2_max_concurrent_streams = 900  # the priority library under hypercorn stops at 1000
    c.keep_alive_max_requests = maxsize  # after that many it cuts the calls that are running
    c.keep_alive_timeout = maxsize  # the host closes its connection, not the component
    c.graceful_timeout = grace + 60  # the caller stops the calls itself
    return c
