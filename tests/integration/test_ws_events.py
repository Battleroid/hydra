"""WebSocket event stream integration tests."""
import asyncio
import json
import pytest
from hls_hydra.api.ws.manager import WSManager


async def test_broadcast_reaches_connected_client():
    """Broadcast sends JSON to all connected clients."""
    mgr = WSManager()

    class MockWS:
        def __init__(self):
            self.sent = []
            self.accepted = False

        async def accept(self):
            self.accepted = True

        async def send_text(self, text):
            self.sent.append(json.loads(text))

    ws = MockWS()
    cid = await mgr.connect(ws)
    assert ws.accepted

    await mgr.broadcast({"type": "job_status", "job_id": "abc", "status": "running"})
    assert len(ws.sent) == 1
    assert ws.sent[0]["type"] == "job_status"
    assert "ts" in ws.sent[0]


async def test_disconnect_removes_client():
    mgr = WSManager()

    class MockWS:
        async def accept(self): pass
        async def send_text(self, text): pass

    cid = await mgr.connect(MockWS())
    assert mgr.connection_count == 1
    mgr.disconnect(cid)
    assert mgr.connection_count == 0


async def test_broadcast_cleans_up_dead_connections():
    """Disconnected clients are removed during broadcast."""
    mgr = WSManager()

    class DeadWS:
        async def accept(self): pass
        async def send_text(self, text):
            from starlette.websockets import WebSocketDisconnect
            raise WebSocketDisconnect()

    await mgr.connect(DeadWS())
    assert mgr.connection_count == 1
    await mgr.broadcast({"type": "test"})
    assert mgr.connection_count == 0


async def test_multiple_clients_all_receive():
    mgr = WSManager()
    received = []

    class MockWS:
        async def accept(self): pass
        async def send_text(self, text):
            received.append(json.loads(text))

    await mgr.connect(MockWS())
    await mgr.connect(MockWS())
    await mgr.broadcast({"type": "ping"})
    assert len(received) == 2
