#!/usr/bin/env python3
"""Sync LiteLLM/sub2api model pricing into DEEIX Chat.

The sub2api pricing file uses USD/token. DEEIX stores nanousd per million
tokens, so the conversion factor is 1e15.
"""

from __future__ import annotations

import argparse
import json
import re
import sqlite3
from dataclasses import dataclass
from datetime import datetime, timezone
from difflib import SequenceMatcher
from pathlib import Path
from typing import Any


DEFAULT_DEEIX_DB = Path("/opt/deeix-chat/data/deeix.db")
DEFAULT_SUB2API_PRICING = Path("/opt/sub2api/data/model_pricing.json")

NANOUSD_PER_USD = 1_000_000_000
TOKEN_TO_MILLION_TOKEN_FACTOR = 1_000_000
USD_PER_TOKEN_TO_NANOUSD_PER_M_TOKENS = NANOUSD_PER_USD * TOKEN_TO_MILLION_TOKEN_FACTOR

VENDOR_PROVIDER_HINTS = {
    "anthropic": ("anthropic", "claude"),
    "deepseek": ("deepseek",),
    "google": ("gemini", "vertex_ai"),
    "openai": ("openai", "gpt", "o1", "o3", "o4"),
    "zhipu": ("zhipu", "glm", "zai"),
}

FAMILY_TOKENS = (
    "claude",
    "deepseek",
    "gemini",
    "glm",
    "gpt",
    "o1",
    "o3",
    "o4",
    "qwen",
)

FAMILY_FALLBACK_THRESHOLD = 0.58

NOISE_TOKENS = {
    "api",
    "chat",
    "customtools",
    "fp8",
    "high",
    "latest",
    "low",
    "preview",
    "search",
}


@dataclass(frozen=True)
class PricingRow:
    platform_model_name: str
    source_model_name: str
    input_nanousd_per_m_tokens: int
    cache_read_nanousd_per_m_tokens: int
    cache_write_nanousd_per_m_tokens: int
    output_nanousd_per_m_tokens: int


@dataclass(frozen=True)
class ActiveModel:
    name: str
    vendor: str


@dataclass(frozen=True)
class MatchCandidate:
    source_model_name: str
    score: float
    reason: str


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="Sync sub2api model_pricing.json into DEEIX billing_model_prices.")
    parser.add_argument("--deeix-db", type=Path, default=DEFAULT_DEEIX_DB)
    parser.add_argument("--sub2api-pricing", type=Path, default=DEFAULT_SUB2API_PRICING)
    parser.add_argument("--dry-run", action="store_true", help="Print planned changes without writing the database.")
    parser.add_argument("--no-backup", action="store_true", help="Skip creating a SQLite backup before writing.")
    parser.add_argument("--no-fuzzy", action="store_true", help="Only import exact sub2api model names; do not add fuzzy aliases.")
    parser.add_argument("--fuzzy-threshold", type=float, default=0.74)
    return parser.parse_args()


def utc_timestamp() -> str:
    return datetime.now(timezone.utc).strftime("%Y-%m-%d %H:%M:%S.%f+00:00")


def backup_sqlite(db_path: Path) -> Path:
    stamp = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ")
    backup_path = db_path.with_name(f"{db_path.name}.before-sub2api-pricing-{stamp}.bak")
    src = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)
    try:
        dst = sqlite3.connect(str(backup_path))
        try:
            src.backup(dst)
        finally:
            dst.close()
    finally:
        src.close()
    return backup_path


def load_pricing(path: Path) -> dict[str, dict[str, Any]]:
    raw = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(raw, dict):
        raise ValueError(f"{path} must contain a JSON object")
    result: dict[str, dict[str, Any]] = {}
    for name, item in raw.items():
        if isinstance(name, str) and isinstance(item, dict):
            result[name] = item
    return result


def to_nanousd_per_m_tokens(value: Any) -> int:
    if value is None or value == "":
        return 0
    return int(round(float(value) * USD_PER_TOKEN_TO_NANOUSD_PER_M_TOKENS))


def is_usable_token_pricing(item: dict[str, Any]) -> bool:
    keys = (
        "input_cost_per_token",
        "cache_read_input_token_cost",
        "cache_creation_input_token_cost",
        "output_cost_per_token",
    )
    return any(item.get(key) not in (None, "") for key in keys)


def cache_write_rate(item: dict[str, Any]) -> int:
    provider = str(item.get("litellm_provider") or "").lower()
    if provider == "anthropic":
        # DEEIX multiplies Anthropic cache-write base rates by timeout
        # internally, so store the base input rate to avoid double charging.
        return to_nanousd_per_m_tokens(item.get("input_cost_per_token"))
    return to_nanousd_per_m_tokens(item.get("cache_creation_input_token_cost"))


def row_from_source(platform_model_name: str, source_model_name: str, item: dict[str, Any]) -> PricingRow:
    return PricingRow(
        platform_model_name=platform_model_name,
        source_model_name=source_model_name,
        input_nanousd_per_m_tokens=to_nanousd_per_m_tokens(item.get("input_cost_per_token")),
        cache_read_nanousd_per_m_tokens=to_nanousd_per_m_tokens(item.get("cache_read_input_token_cost")),
        cache_write_nanousd_per_m_tokens=cache_write_rate(item),
        output_nanousd_per_m_tokens=to_nanousd_per_m_tokens(item.get("output_cost_per_token")),
    )


def normalize_name(value: str) -> str:
    value = value.rsplit("/", 1)[-1].lower()
    value = re.sub(r"[^a-z0-9]+", "-", value)
    return value.strip("-")


def tokens(value: str) -> list[str]:
    return [part for part in normalize_name(value).split("-") if part and part not in NOISE_TOKENS]


def family_token(value: str) -> str:
    token_set = set(tokens(value))
    for token in FAMILY_TOKENS:
        if token in token_set:
            return token
    return ""


def provider_matches_vendor(vendor: str, source_name: str, source_item: dict[str, Any]) -> bool:
    hints = VENDOR_PROVIDER_HINTS.get(vendor.lower())
    if not hints:
        return False
    haystack = f"{source_name} {source_item.get('litellm_provider', '')}".lower()
    return any(hint in haystack for hint in hints)


def match_score(target: str, source: str) -> float:
    target_norm = normalize_name(target)
    source_norm = normalize_name(source)
    sequence_score = SequenceMatcher(None, target_norm, source_norm).ratio()
    target_tokens = set(tokens(target))
    source_tokens = set(tokens(source))
    overlap_score = 0.0
    if target_tokens:
        overlap_score = len(target_tokens & source_tokens) / len(target_tokens)
    return sequence_score * 0.65 + overlap_score * 0.35


def best_fuzzy_match(
    model: ActiveModel,
    pricing: dict[str, dict[str, Any]],
    threshold: float,
) -> MatchCandidate | None:
    target_family = family_token(model.name)
    if not target_family:
        return None

    best: MatchCandidate | None = None
    for source_name, item in pricing.items():
        if not is_usable_token_pricing(item):
            continue
        if not provider_matches_vendor(model.vendor, source_name, item):
            continue
        source_family = family_token(source_name)
        if source_family != target_family:
            continue
        score = match_score(model.name, source_name)
        if best is None or score > best.score:
            best = MatchCandidate(source_name, score, "same_vendor_family")

    if best is None:
        return None
    if best.score < threshold and best.score < FAMILY_FALLBACK_THRESHOLD:
        return None
    return best


def load_active_models(con: sqlite3.Connection) -> list[ActiveModel]:
    con.row_factory = sqlite3.Row
    rows = con.execute(
        "select name, vendor from llm_platform_models where status = 'active' order by sort_order, id"
    ).fetchall()
    return [ActiveModel(str(row["name"]), str(row["vendor"] or "")) for row in rows]


def build_rows(
    pricing: dict[str, dict[str, Any]],
    active_models: list[ActiveModel],
    fuzzy_threshold: float,
    fuzzy_enabled: bool,
) -> tuple[list[PricingRow], list[MatchCandidate], list[ActiveModel]]:
    rows: list[PricingRow] = []
    imported_names: set[str] = set()
    for source_name, item in pricing.items():
        if not is_usable_token_pricing(item):
            continue
        rows.append(row_from_source(source_name, source_name, item))
        imported_names.add(source_name)

    fuzzy_matches: list[MatchCandidate] = []
    unmatched: list[ActiveModel] = []
    if not fuzzy_enabled:
        return rows, fuzzy_matches, active_models

    pricing_names_lower = {name.lower() for name in imported_names}
    for model in active_models:
        if model.name.lower() in pricing_names_lower:
            continue
        match = best_fuzzy_match(model, pricing, fuzzy_threshold)
        if match is None:
            unmatched.append(model)
            continue
        rows.append(row_from_source(model.name, match.source_model_name, pricing[match.source_model_name]))
        fuzzy_matches.append(MatchCandidate(f"{model.name} <= {match.source_model_name}", match.score, match.reason))

    return rows, fuzzy_matches, unmatched


def upsert_rows(con: sqlite3.Connection, rows: list[PricingRow]) -> None:
    now = utc_timestamp()
    with con:
        for row in rows:
            con.execute(
                """
                insert into billing_model_prices (
                    created_at, updated_at, deleted_at,
                    platform_model_name, currency, is_free, pricing_mode,
                    input_nanousd_per_m_tokens, cache_read_nanousd_per_m_tokens,
                    cache_write_nanousd_per_m_tokens, output_nanousd_per_m_tokens,
                    call_nanousd_per_call, duration_nanousd_per_second, tiered_pricing_json
                ) values (?, ?, null, ?, 'USD', 0, 'token', ?, ?, ?, ?, 0, 0, '{}')
                on conflict(platform_model_name) do update set
                    updated_at = excluded.updated_at,
                    deleted_at = null,
                    currency = excluded.currency,
                    is_free = excluded.is_free,
                    pricing_mode = excluded.pricing_mode,
                    input_nanousd_per_m_tokens = excluded.input_nanousd_per_m_tokens,
                    cache_read_nanousd_per_m_tokens = excluded.cache_read_nanousd_per_m_tokens,
                    cache_write_nanousd_per_m_tokens = excluded.cache_write_nanousd_per_m_tokens,
                    output_nanousd_per_m_tokens = excluded.output_nanousd_per_m_tokens,
                    call_nanousd_per_call = 0,
                    duration_nanousd_per_second = 0,
                    tiered_pricing_json = '{}'
                """,
                (
                    now,
                    now,
                    row.platform_model_name,
                    row.input_nanousd_per_m_tokens,
                    row.cache_read_nanousd_per_m_tokens,
                    row.cache_write_nanousd_per_m_tokens,
                    row.output_nanousd_per_m_tokens,
                ),
            )


def main() -> None:
    args = parse_args()
    pricing = load_pricing(args.sub2api_pricing)
    con = sqlite3.connect(str(args.deeix_db), timeout=10)
    con.execute("pragma busy_timeout=10000")
    active_models = load_active_models(con)
    rows, fuzzy_matches, unmatched = build_rows(
        pricing,
        active_models,
        args.fuzzy_threshold,
        fuzzy_enabled=not args.no_fuzzy,
    )

    exact_count = sum(1 for row in rows if row.platform_model_name == row.source_model_name)
    alias_count = len(rows) - exact_count
    print(f"source_pricing={args.sub2api_pricing}")
    print(f"deeix_db={args.deeix_db}")
    print(f"exact_rows={exact_count}")
    print(f"alias_rows={alias_count}")
    if fuzzy_matches:
        print("fuzzy_aliases:")
        for match in fuzzy_matches:
            print(f"  {match.source_model_name} score={match.score:.3f} reason={match.reason}")
    if unmatched:
        print("unmatched_active_models:")
        for item in unmatched:
            print(f"  {item.name} vendor={item.vendor}")

    if args.dry_run:
        print("dry_run=true")
        return

    backup_path: Path | None = None
    if not args.no_backup:
        backup_path = backup_sqlite(args.deeix_db)
    upsert_rows(con, rows)
    if backup_path is not None:
        print(f"backup={backup_path}")
    print(f"upserted={len(rows)}")


if __name__ == "__main__":
    main()
