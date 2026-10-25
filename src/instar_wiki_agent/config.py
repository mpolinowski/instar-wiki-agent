"""Runtime configuration loaded from the environment / ``.env`` file.

Every external dependency (camera, wiki search, LLM) is configured through the
process environment. A ``.env`` file is loaded on import so the app runs out of
the box without exporting variables by hand. ``.env.example`` ships with the
same keys and placeholder values.

Required environment variables (see ``.env.example``):

    INSTAR_WIKI_BASE_EN        e.g. https://wiki.instar.com/en
    INSTAR_WIKI_BASE_DE        e.g. https://wiki.instar.com/de
    INSTAR_SEARCH_EN           e.g. https://search.instar.wiki/wiki_en/_search
    INSTAR_SEARCH_DE           e.g. https://search.instar.wiki/wiki_de/_search
    LLM_MODEL                  e.g. qwen3.8:latest
    LLM_BASE_URL               e.g. http://localhost:11434/v1

Optional - camera (the camera tools report "no camera configured" instead
of crashing when these are absent or the camera is unreachable):

    INSTAR_DEVICE_URL          e.g. http://192.168.2.224
    INSTAR_DEVICE_USERNAME     e.g. admin
    INSTAR_DEVICE_PASSWORD     e.g. P@ssword123

Optional (sensible defaults):

    LLM_TEMPERATURE            0.6
    LLM_TOP_P                  0.95
    LLM_API_KEY                ollama
    CODE_COLLECTION            object_detection
    CODE_EMBEDDING_MODEL       qwen3-embedding:0.6b
    CODE_DB_DIR                <project root>/db/object_detection
    CODE_ASSETS_DIR            <project root>/assets/object-detection
    CODE_EMBEDDING_BASE_URL    <falls back to LLM_BASE_URL>
"""

from __future__ import annotations

import os
from functools import lru_cache
from pathlib import Path
from urllib.parse import urlsplit

from dotenv import load_dotenv
from pydantic import BaseModel, Field, field_validator

# The project root is two levels up from this file
# (src/instar_wiki_agent/config.py -> instar-wiki-agent/).
_PROJECT_ROOT = Path(__file__).resolve().parents[2]

# Load .env from the project root. `load_dotenv()` with no argument also walks
# up from the current working directory; loading the root explicitly makes the
# app independent of where it is launched from. Real environment variables
# always take precedence over .env (load_dotenv never overrides them).
load_dotenv(_PROJECT_ROOT / ".env")
load_dotenv()


class ConfigError(RuntimeError):
    """Raised when required configuration is missing or malformed."""


def _require(name: str) -> str:
    value = os.environ.get(name)
    if value is None or value.strip() == "":
        raise ConfigError(
            f"Missing required environment variable {name}. "
            "Copy .env.example to .env and fill in your camera, wiki, and LLM "
            "details."
        )
    return value


def _opt_float(name: str, default: float) -> float:
    raw = os.environ.get(name)
    if raw is None or raw.strip() == "":
        return default
    try:
        value = float(raw)
    except ValueError as exc:  # pragma: no cover - defensive
        raise ConfigError(f"{name} must be a number, got {raw!r}") from exc
    if not 0.0 <= value <= 1.0:
        raise ConfigError(f"{name} must be between 0 and 1, got {value}")
    return value


def _check_scheme_host(value: str, label: str) -> str:
    parsed = urlsplit(value)
    if parsed.scheme not in {"http", "https"} or not parsed.hostname:
        raise ConfigError(f"{label} must be a valid http(s) URL: {value!r}")
    if parsed.username or parsed.password:
        raise ConfigError(f"{label} must not embed credentials: {value!r}")
    return value


NO_CAMERA_MESSAGE = (
    "No camera is configured. Set INSTAR_DEVICE_URL (and optionally "
    "INSTAR_DEVICE_USERNAME / INSTAR_DEVICE_PASSWORD) in the environment, "
    "then restart the app to enable camera inspection."
)


class DeviceConfig(BaseModel):
    """Connection details for the local camera.

    The camera is OPTIONAL: a missing base URL simply means the camera
    tools answer with NO_CAMERA_MESSAGE instead of the app failing to start.
    A base URL that is present but malformed is still a config error.
    """

    base_url: str | None = Field(default=None, description="e.g. http://192.168.2.224")
    username: str = ""
    password: str = ""
    timeout: float = Field(default=5.0, description="Per-request timeout in seconds")

    @field_validator("base_url")
    @classmethod
    def _check_base_url(cls, value: str | None) -> str | None:
        if value is None or value.strip() == "":
            return None
        parsed = urlsplit(value.rstrip("/"))
        if parsed.scheme not in {"http", "https"} or not parsed.hostname:
            raise ValueError("INSTAR_DEVICE_URL must be a valid http(s) URL")
        if parsed.path not in {"", "/"} or parsed.query or parsed.fragment:
            raise ValueError(
                "INSTAR_DEVICE_URL must be just scheme://host[:port] with "
                "no path, query, or fragment"
            )
        if parsed.username or parsed.password:
            raise ValueError(
                "INSTAR_DEVICE_URL must not embed credentials; use "
                "INSTAR_DEVICE_USERNAME / INSTAR_DEVICE_PASSWORD instead"
            )
        return value.rstrip("/")

    @property
    def configured(self) -> bool:
        """True when there is a URL to talk to at all."""
        return self.base_url is not None


class WikiConfig(BaseModel):
    """Wiki + search endpoints for BOTH languages (the agent is bilingual).

    The evaluator node picks the EN or DE pair per query; the scrape allowlist
    is derived from the configured hosts.
    """

    en_base: str = Field(description="e.g. https://wiki.instar.com/en")
    de_base: str = Field(description="e.g. https://wiki.instar.com/de")
    en_search: str = Field(description="Elasticsearch _search endpoint (EN)")
    de_search: str = Field(description="Elasticsearch _search endpoint (DE)")

    @field_validator("en_base", "de_base", "en_search", "de_search")
    @classmethod
    def _check_url(cls, value: str) -> str:
        _check_scheme_host(value, "WIKI url")
        return value

    @property
    def scrape_hosts(self) -> frozenset[str]:
        """The hosts the scraper is allowed to fetch (security gate)."""
        return frozenset(
            {
                urlsplit(self.en_base).hostname or "",
                urlsplit(self.de_base).hostname or "",
            }
        ) - {""}


class LLMConfig(BaseModel):
    """Any OpenAI-compatible chat endpoint (Ollama, vLLM, OpenAI, ...)."""

    model: str
    temperature: float = 0.6
    top_p: float = 0.95
    base_url: str
    api_key: str = "ollama"

    @field_validator("base_url")
    @classmethod
    def _check_url(cls, value: str) -> str:
        _check_scheme_host(value, "LLM_BASE_URL")
        return value


class CodebaseConfig(BaseModel):
    """Local vector index over the annotated object-detection source code.

    Points at the Chroma collection under ``<root>/db`` and the annotated
    assets it was built from (fallback location when a stored absolute path
    no longer exists). Embeddings are generated by the local Ollama model -
    the same server as the chat LLM by default.
    """

    collection: str = "object_detection"
    db_dir: Path = _PROJECT_ROOT / "db" / "object_detection"
    assets_dir: Path = _PROJECT_ROOT / "assets" / "object-detection"
    embedding_model: str = "qwen3-embedding:0.6b"
    embedding_base_url: str = Field(default="", description="falls back to LLM_BASE_URL")

    @field_validator("embedding_base_url")
    @classmethod
    def _check_emb_url(cls, value: str) -> str:
        if value:
            _check_scheme_host(value, "CODE_EMBEDDING_BASE_URL")
        return value


class Settings(BaseModel):
    """Aggregate runtime settings for the whole application."""

    device: DeviceConfig
    wiki: WikiConfig
    llm: LLMConfig
    # Defaults point at <project root>/db and /assets; get_settings() applies
    # the CODE_* environment overrides on top.
    codebase: CodebaseConfig = Field(default_factory=CodebaseConfig)
    # Plan lifecycle (approval window) and tool output handling.
    max_plan_age_seconds: int = Field(
        default=600, description="A plan is only executable within this window"
    )
    max_response_length: int = Field(
        default=10_000, description="Truncation cap for camera tool output"
    )
    # One checkpoint thread per UI session; Streamlit creates a fresh one per
    # chat via st.session_state, this is the fallback for API/CLI callers.
    thread_id: str = "instar-wiki-agent"


@lru_cache(maxsize=1)
def get_settings() -> Settings:
    """Read settings from the environment once and cache them.

    Reading at call time (rather than import time) lets tests set environment
    variables before the first call and swap in a different environment.
    """
    return Settings(
        device=DeviceConfig(
            base_url=os.environ.get("INSTAR_DEVICE_URL") or None,
            username=os.environ.get("INSTAR_DEVICE_USERNAME") or "",
            password=os.environ.get("INSTAR_DEVICE_PASSWORD") or "",
        ),
        wiki=WikiConfig(
            en_base=_require("INSTAR_WIKI_BASE_EN"),
            de_base=_require("INSTAR_WIKI_BASE_DE"),
            en_search=_require("INSTAR_SEARCH_EN"),
            de_search=_require("INSTAR_SEARCH_DE"),
        ),
        llm=LLMConfig(
            model=_require("LLM_MODEL"),
            base_url=_require("LLM_BASE_URL"),
            temperature=_opt_float("LLM_TEMPERATURE", 0.6),
            top_p=_opt_float("LLM_TOP_P", 0.95),
            api_key=os.environ.get("LLM_API_KEY", "ollama") or "ollama",
        ),
        codebase=CodebaseConfig(
            collection=os.environ.get("CODE_COLLECTION", "object_detection"),
            db_dir=Path(os.environ.get("CODE_DB_DIR")
                        or _PROJECT_ROOT / "db" / "object_detection"),
            assets_dir=Path(
                os.environ.get("CODE_ASSETS_DIR")
                or _PROJECT_ROOT / "assets" / "object-detection"
            ),
            embedding_model=os.environ.get(
                "CODE_EMBEDDING_MODEL", "qwen3-embedding:0.6b"
            ),
            embedding_base_url=os.environ.get("CODE_EMBEDDING_BASE_URL", ""),
        ),
    )


def reset_settings() -> None:
    """Clear the settings cache (used by tests after changing the environment)."""
    get_settings.cache_clear()


__all__ = [
    "CodebaseConfig",
    "ConfigError",
    "DeviceConfig",
    "LLMConfig",
    "NO_CAMERA_MESSAGE",
    "Settings",
    "WikiConfig",
    "get_settings",
    "reset_settings",
]
