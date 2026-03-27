"""WebSocket connection registry and event broadcast."""
from __future__ import annotations
import json
import logging
import uuid
from datetime import datetime, timezone

from fastapi import WebSocket
from starlette.websockets import WebSocketDisconnect

logger = logging.getLogger(__name__)


class WSManager:
    def __init__(self):
        self._connections: dict[str, WebSocket] = {}

    async def connect(self, ws: WebSocket, client_id: str | None = None) -> str:
        await ws.accept()
        cid = client_id or str(uuid.uuid4())
        self._connections[cid] = ws
        logger.debug("WS client %s connected (%d total)", cid, len(self._connections))
        return cid

    def disconnect(self, client_id: str) -> None:
        self._connections.pop(client_id, None)
        logger.debug("WS client %s disconnected (%d total)", client_id, len(self._connections))

    async def broadcast(self, event: dict) -> None:
        if not self._connections:
            return
        if "ts" not in event:
            event["ts"] = datetime.now(timezone.utc).isoformat()
        payload = json.dumps(event)
        dead = []
        for cid, ws in list(self._connections.items()):
            try:
                await ws.send_text(payload)
            except (WebSocketDisconnect, RuntimeError):
                dead.append(cid)
        for cid in dead:
            self.disconnect(cid)

    @property
    def connection_count(self) -> int:
        return len(self._connections)


# Global singleton used by app and job runner
ws_manager = WSManager()
