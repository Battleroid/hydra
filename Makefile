.PHONY: install dev test test-unit test-integration lint typecheck run migrate docker-build docker-up

install:
	pip install -e .

dev:
	pip install -e ".[dev]"
	playwright install chromium

test: test-unit test-integration

test-unit:
	pytest tests/unit/ -v --cov=src/hls_hydra --cov-report=term-missing

test-integration:
	pytest tests/integration/ -v --timeout=60

lint:
	ruff check src/ tests/
	ruff format --check src/ tests/

typecheck:
	mypy src/

run:
	python -m hls_hydra

migrate:
	alembic upgrade head

docker-build:
	docker build -t hls-hydra .

docker-up:
	docker compose up -d

docker-down:
	docker compose down
