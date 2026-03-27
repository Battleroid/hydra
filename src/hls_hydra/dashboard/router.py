from pathlib import Path
from fastapi import APIRouter
from fastapi.staticfiles import StaticFiles

STATIC_DIR = Path(__file__).parent / "static"

def get_dashboard_router() -> APIRouter:
    router = APIRouter()
    return router

def mount_dashboard(app) -> None:
    app.mount("/", StaticFiles(directory=str(STATIC_DIR), html=True), name="dashboard")
