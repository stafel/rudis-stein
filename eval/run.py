#!/usr/bin/env python3
"""Black-box telemetry evaluation for shop-sim.

    ./eval/run.py                      # capture, oracle, investigate, judge, report
    ./eval/run.py --skip-agent         # deterministic oracle only
    ./eval/run.py --oracle-only        # alias for the above
    ./eval/run.py --capture-only       # just produce a capture and stop
    ./eval/run.py --config eval/config.yaml

The harness needs no collector, no Prometheus/Loki/Tempo and no container
runtime: `shop-sim` writes the OTLP records it would have sent to JSONL, and the
warehouse loads them into SQLite. The investigator sees only the query tools,
never the capture files.
"""

from __future__ import annotations

import argparse
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

from lib import config, runner  # noqa: E402


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--config", help="config file (default: eval/config.yaml)")
    parser.add_argument("--variant", help="fault preset, default from config")
    parser.add_argument("--window", help="compression window, e.g. 45m")
    parser.add_argument("--seed", type=int, help="override the scenario seed")
    parser.add_argument("--profile", help="volume profile: vm or small")
    parser.add_argument("--brief", help="incident brief to give the investigator, "
                                        "default eval/briefs/<variant>.md")
    parser.add_argument("--out", help="output directory, default eval/reports")
    parser.add_argument("--run-id", help="explicit run id (directory name)")
    parser.add_argument("--simtags", action="store_true",
                        help="keep the shop_sim.* identity attributes (breaks blindness)")
    parser.add_argument("--rebuild", action="store_true", help="rebuild bin/shop-sim first")
    parser.add_argument("--skip-agent", action="store_true", help="no LLM investigator")
    parser.add_argument("--oracle-only", action="store_true", help="alias for --skip-agent")
    parser.add_argument("--skip-judge", action="store_true", help="investigator without a judge")
    parser.add_argument("--capture-only", action="store_true", help="capture and stop")
    parser.add_argument("--keep-warehouse", action="store_true",
                        help="keep warehouse.db even when the config says otherwise")
    args = parser.parse_args(argv)

    try:
        settings = config.load(args.config)
    except config.ConfigError as exc:
        print(f"eval: {exc}", file=sys.stderr)
        return 2

    if args.variant:
        settings.capture.variant = args.variant
    if args.window:
        settings.capture.window = args.window
    if args.seed:
        settings.capture.seed = args.seed
    if args.profile:
        settings.capture.profile = args.profile
    if args.brief:
        settings.brief = args.brief
    if args.out:
        settings.out_dir = args.out
    settings.use_variant_brief()
    if args.simtags:
        settings.capture.sim_tags = True
    if args.keep_warehouse:
        settings.keep_warehouse = True

    if args.capture_only:
        from lib.runner import capture, ensure_binary

        ensure_binary(settings, rebuild=args.rebuild)
        out = settings.resolve_path(settings.out_dir) / (args.run_id or "capture")
        out.mkdir(parents=True, exist_ok=True)
        info = capture(settings, out, rebuild=False)
        print(info["capture_dir"])
        return 0

    return runner.main(
        settings,
        run_id=args.run_id,
        rebuild=args.rebuild,
        skip_agent=args.skip_agent or args.oracle_only,
        skip_judge=args.skip_judge,
    )


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
