FROM python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016
COPY --from=ghcr.io/astral-sh/uv:0.11.0@sha256:e49fde5daf002023f0a2e2643861ce9ca8a8da5b73d0e6db83ef82ff99969baf /uv /usr/local/bin/uv
WORKDIR /app
COPY pyproject.toml uv.lock README.md ./
COPY src ./src
COPY scenarios ./scenarios
RUN uv sync --frozen --no-dev
ENV PATH="/app/.venv/bin:$PATH"
# Agents take work from the internet (tunnels, Compose ports) and hold the Bifrost identity: never root.
# A home directory: matplotlib (report-writer) keeps its font cache there.
RUN useradd --system --uid 10001 --create-home app
USER app
