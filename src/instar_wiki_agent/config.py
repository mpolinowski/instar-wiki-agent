"""Runtime configuration loaded from the environment / ``.env`` file.

Every external dependency (camera, wiki search, LLM) is configured through the
process environment. A ``.env`` file is loaded on import so the app runs out of
the box without exporting variables by hand. ``.env.example`` ships with the
same keys and placeholder values.

Required environment variables (see ``.env.example``):

    INSTAR_DEVICE_URL          e.g. http://192.168.2.224
    INSTAR_DEVICE_USERNAME     e.g. admin
    INSTAR_DEVICE_PASSWORD     e.g. P@ssword123
    INSTAR_WIKI_BASE_EN        e.g. https://wiki.instar.com/en
    INSTAR_WIKI_BASE_DE        e.g. https://wiki.instar.com/de
    INSTAR_SEARCH_EN           e.g. https://search.instar.wiki/wiki_en/_search
    INSTAR_SEARCH_DE           e.g. https://search.instar.wiki/wiki_de/_search
    LLM_MODEL                  e.g. qwen3.8:latest
    LLM_BASE_URL               e.g. http://localhost:11434/v1

Optional (sensible defaults):

    LLM_TEMPERATURE            0.6
    LLM_TOP_P                  0.95
    LLM_API_KEY                ollama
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


class DeviceConfig(BaseModel):
    """Connection details for the local camera."""

    base_url: str = Field(description="Camera base URL, e.g. http://192.168.2.224")
    username: str
    password: str
    timeout: float = Field(default=5.0, description="Per-request timeout in seconds")

    @field_validator("base_url")
    @classmethod
    def _check_base_url(cls, value: str) -> str:
        parsed = urlsplit(value.rstrip("/"))
        if parsed.scheme not in {"http", "https"} or not parsed.hostname:
            raise ValueError("INSTAR_DEVICE_URL must be a valid http(s) URL")
        if parsed.path not in {"", "/"} or parsed.query or parsed.fragment:
            raise ValueError(
                "INSTAR_DEVICE_URL must be just scheme://host[:port] with no "
                "path, query, or fragment"
            )
        if parsed.username or parsed.password:
            raise ValueError(
                "INSTAR_DEVICE_URL must not embed credentials; use "
                "INSTAR_DEVICE_USERNAME / INSTAR_DEVICE_PASSWORD instead"
            )
        return value.rstrip("/")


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


class Settings(BaseModel):
    """Aggregate runtime settings for the whole application."""

    device: DeviceConfig
    wiki: WikiConfig
    llm: LLMConfig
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
            base_url=_require("INSTAR_DEVICE_URL"),
            username=_require("INSTAR_DEVICE_USERNAME"),
            password=_require("INSTAR_DEVICE_PASSWORD"),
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
    )


def reset_settings() -> None:
    """Clear the settings cache (used by tests after changing the environment)."""
    get_settings.cache_clear()


__all__ = [
    "ConfigError",
    "DeviceConfig",
    "LLMConfig",
    "Settings",
    "WikiConfig",
    "get_settings",
    "reset_settings",
]
