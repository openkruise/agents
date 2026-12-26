"""The ``openkruise_agent_sandbox`` terminal backend provider: classification, health checks, creation."""

from __future__ import annotations

import importlib.util
import logging
import os
from typing import Any, Optional

from agent.terminal_env_provider import TerminalEnvironmentProvider

logger = logging.getLogger(__name__)

_DEFAULT_TTL = 3600


def _terminal_config() -> dict:
    from hermes_cli.config import load_config_readonly
    terminal = load_config_readonly().get("terminal")
    return terminal if isinstance(terminal, dict) else {}


def _setting(key: str, env_name: str, default=None):
    """config.yaml wins over the environment, matching the built-in backends' precedence."""
    value = _terminal_config().get(key)
    if value is None or not str(value).strip():
        from hermes_cli.config import get_env_value
        value = get_env_value(env_name)
    if value is None or not str(value).strip():
        return default
    return value


def configured_template() -> str:
    """Name of the SandboxSet (warm pool) to claim from. There is no sensible default."""
    return str(_setting("oka_sandbox_template", "OKA_SANDBOX_TEMPLATE", "") or "").strip()


def _as_bool(value, default: bool) -> bool:
    if value is None:
        return default
    return str(value).strip().lower() in {"1", "true", "yes", "on"}


def _api_key() -> Optional[str]:
    from agent.secret_scope import get_secret
    return get_secret("E2B_API_KEY")


class OpenKruiseSandboxProvider(TerminalEnvironmentProvider):
    """Runs Hermes' execution surface in an OpenKruise Agents sandbox."""

    is_remote = True
    is_container = True
    # Reuse is keyed by task, so two ephemeral sessions must not share one identity.
    session_isolated_when_nonpersistent = True

    @property
    def name(self) -> str:
        return "openkruise_agent_sandbox"

    @property
    def display_name(self) -> str:
        return "OpenKruise Agents Sandbox"

    @property
    def description(self) -> str:
        return "Run commands in an OpenKruise Agents sandbox."

    @property
    def env_description(self) -> str:
        return "an OpenKruise Agents sandbox (Linux)"

    @property
    def skip_container_guards(self) -> bool:
        # The sandbox is isolated and has no host path mounts, so it is disposable enough.
        return True

    @property
    def cache_path_base(self) -> Optional[str]:
        return "~/.hermes"

    @property
    def default_cwd(self) -> Optional[str]:
        return "~"

    @property
    def strip_env_keys(self) -> frozenset:
        return frozenset({"E2B_API_KEY", "E2B_ACCESS_TOKEN", "E2B_ADMIN_KEY"})

    def is_available(self) -> bool:
        # Cheap and offline: this runs during UI paints. The API key is read from the
        # profile's secret store, never fetched from the cluster here.
        if importlib.util.find_spec("e2b") is None:
            return False
        if not configured_template():
            return False
        try:
            from hermes_cli.config import get_env_value
            if not get_env_value("E2B_DOMAIN"):
                return False
        except Exception:
            return False
        try:
            return bool(_api_key())
        except Exception:
            return False

    def check_requirements(self, config: dict[str, Any]) -> bool:
        if importlib.util.find_spec("e2b") is None:
            logger.error("openkruise_agent_sandbox: the e2b package is missing; "
                         "enable the plugin so its declared dependencies are prepared")
            return False
        if not configured_template():
            logger.error("openkruise_agent_sandbox: set terminal.oka_sandbox_template (or "
                         "OKA_SANDBOX_TEMPLATE) to the name of your SandboxSet")
            return False
        return self.is_available()

    def setup_instructions(self) -> list[str]:
        return [
            "Set terminal.oka_sandbox_template to your SandboxSet name.",
            "Set E2B_DOMAIN to your sandbox-manager domain and E2B_API_KEY to a team API key.",
            "For a self-signed sandbox-manager certificate, export SSL_CERT_FILE pointing at its CA.",
        ]

    def create_environment(self, *, cwd: str, timeout: int, task_id: str = "default",
                           image: Optional[str] = None,
                           container_config: Optional[dict[str, Any]] = None, **kwargs: Any):
        from agent.secret_scope import serves_routed_profile

        from .env import OpenKruiseSandboxEnvironment

        template = (image or "").strip() or configured_template()
        if not template:
            raise ValueError("openkruise_agent_sandbox: no SandboxSet configured; set "
                             "terminal.oka_sandbox_template or OKA_SANDBOX_TEMPLATE")
        api_key = _api_key()
        if not api_key and serves_routed_profile():
            raise ValueError("E2B_API_KEY is not set for this profile: add it to this profile's "
                             ".env (or its secret source). Another profile's key is never used.")

        from hermes_cli.config import get_env_value
        cc = container_config or {}
        try:
            ttl = int(_setting("oka_sandbox_ttl", "OKA_SANDBOX_TTL", _DEFAULT_TTL))
        except (TypeError, ValueError):
            ttl = _DEFAULT_TTL
        user = _setting("oka_sandbox_user", "OKA_SANDBOX_USER", "")
        return OpenKruiseSandboxEnvironment(
            template=template,
            cwd=cwd,
            timeout=timeout,
            task_id=task_id,
            persistent=cc.get("container_persistent", True),
            user=str(user).strip() or None,
            ttl=ttl,
            never_timeout=_as_bool(_setting("oka_sandbox_never_timeout",
                                            "OKA_SANDBOX_NEVER_TIMEOUT", "true"), True),
            api_key=api_key,
            domain=get_env_value("E2B_DOMAIN") or os.getenv("E2B_DOMAIN"),
        )
