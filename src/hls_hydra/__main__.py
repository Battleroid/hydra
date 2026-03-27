"""Entry point: python -m hls_hydra"""
import uvicorn
from hls_hydra.config import get_settings


def main() -> None:
    settings = get_settings()
    uvicorn.run(
        "hls_hydra.api.app:create_app",
        factory=True,
        host=settings.api_host,
        port=settings.api_port,
        reload=False,
    )


if __name__ == "__main__":
    main()
