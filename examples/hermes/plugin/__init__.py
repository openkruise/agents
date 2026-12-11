"""openkruise-agent-sandbox — Hermes terminal backend for OpenKruise Agents.

Select it with ``terminal.backend: openkruise_agent_sandbox``. The warm pool comes from
``terminal.oka_sandbox_template`` (or ``OKA_SANDBOX_TEMPLATE``). See README.md.
"""

from __future__ import annotations

import logging

from .provider import OpenKruiseSandboxProvider

logger = logging.getLogger(__name__)


def register(ctx) -> None:
    ctx.register_terminal_environment_provider(OpenKruiseSandboxProvider())
