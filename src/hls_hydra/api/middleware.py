"""API middleware."""
from fastapi.middleware.cors import CORSMiddleware
from hls_hydra.config import get_settings


def add_middleware(app) -> None:
    settings = get_settings()
    app.add_middleware(
        CORSMiddleware,
        allow_origins=settings.cors_origins,
        allow_credentials=True,
        allow_methods=["*"],
        allow_headers=["*"],
    )
