#!/usr/bin/env python3
"""Plot hyperfine results for the Waypoint diff benchmark.

Reads <indir>/<backend>-<scenario>.json (hyperfine --export-json files) and writes:
  scenario-<scenario>.{pdf,png}   one figure per scenario (backends side by side)
  all-scenarios.{pdf,png}         one figure with every scenario x backend
  summary.csv                     table of the statistics behind the figures

Bars show the median; whiskers show min..max over the measured runs; dots show
every individual run.

Usage:
  python3 plot_baselines.py --indir /mydata/baselines --outdir figures
  python3 plot_baselines.py --linear     # linear y axis instead of log
"""
import argparse
import csv
import json
import sys
from pathlib import Path

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt  # noqa: E402
import numpy as np  # noqa: E402

# Display order, labels and colours (solid, saturated, in the style of
# FlashEnv/Firecracker/Podman-type systems plots). The last field is unused
# (kept so the tuple shape stays (key, label, colour, hatch)).
BACKENDS = [
    ("waypoint", "FlashEnv", "#3B73C9", ""),
    ("gnu", "GNU diff", "#7D2E9E", ""),
    ("rsync", "rsync", "#1F9E78", ""),
    ("git", "git", "#FF5A36", ""),
]
SCENARIOS = [
    ("small-A-c1", "Small base\nparent-child, 1 file added"),
    ("small-c1-cN", "Small base\n19 layers apart, 1 file"),
    ("large-A-c1", "Large base (~10k files)\nparent-child, 1 file added"),
    ("large-C-D", "Large base (~10k files)\n100 files, same-size rewrite"),
]
SCENARIO_LABEL = dict(SCENARIOS)

plt.rcParams.update(
    {
        "pdf.fonttype": 42,  # embed TrueType, avoids Type 3 fonts
        "ps.fonttype": 42,
        "font.size": 10,
        "axes.labelsize": 11,
        "axes.titlesize": 10,
        "legend.fontsize": 9.5,
        "xtick.labelsize": 9,
        "ytick.labelsize": 10,
        "axes.spines.top": False,
        "axes.spines.right": False,
        "axes.linewidth": 0.8,
        "grid.color": "#d9d9d9",
        "grid.linewidth": 0.8,
    }
)


def load(indir: Path):
    """Return {(backend, scenario): stats-dict} with times in milliseconds."""
    data = {}
    known = {b[0] for b in BACKENDS}
    for f in sorted(indir.glob("*.json")):
        stem = f.stem
        if "-" not in stem:
            continue
        backend, scenario = stem.split("-", 1)  # backend names contain no '-'
        if backend not in known:
            continue
        r = json.loads(f.read_text())["results"][0]
        if any(code != 0 for code in r["exit_codes"]):
            print(f"warning: {f.name} has non-zero exit codes", file=sys.stderr)
        times = np.array(r["times"]) * 1000.0
        data[(backend, scenario)] = {
            "n": len(times),
            "median": float(np.median(times)),
            "mean": float(np.mean(times)),
            "stddev": float(r["stddev"] * 1000.0),
            "min": float(times.min()),
            "max": float(times.max()),
            "times": times,
        }
    return data


def fmt_ms(v: float) -> str:
    if v >= 1000:
        return f"{v / 1000:.2f} s"
    if v >= 100:
        return f"{v:.0f} ms"
    if v >= 10:
        return f"{v:.1f} ms"
    return f"{v:.2f} ms"


def draw_bar(ax, x, st, color, hatch, width, rng, dots=True, label=True):
    med = st["median"]
    ax.bar(x, med, width, color=color, edgecolor="#333333", linewidth=0.8, zorder=2)
    ax.errorbar(x, med, yerr=[[med - st["min"]], [st["max"] - med]],
                fmt="none", ecolor="#333333", capsize=3, linewidth=1.0, zorder=3)
    if dots:
        jitter = rng.uniform(-width * 0.25, width * 0.25, size=len(st["times"]))
        ax.scatter(x + jitter, st["times"], s=4, color="black", alpha=0.4,
                   zorder=4, linewidths=0)
    if label:
        ax.annotate(fmt_ms(med), (x, st["max"]), xytext=(0, 3),
                    textcoords="offset points", ha="center", va="bottom", fontsize=8)


def style_y(ax, linear, values):
    ax.set_ylabel("time per diff (ms)")
    ax.set_axisbelow(True)
    ax.grid(axis="y", zorder=0)
    if linear:
        ax.set_ylim(0, max(values) * 1.18)
    else:
        ax.set_yscale("log")
        ax.set_ylim(min(values) / 2.5, max(values) * 3)


def plot_scenario(data, scenario, outdir, linear):
    rows = [(b, lab, c, h) for b, lab, c, h in BACKENDS if (b, scenario) in data]
    if not rows:
        return
    fig, ax = plt.subplots(figsize=(3.4, 2.8))
    rng = np.random.default_rng(0)
    xs = np.arange(len(rows))
    vals = []
    for x, (b, lab, c, h) in zip(xs, rows):
        st = data[(b, scenario)]
        draw_bar(ax, x, st, c, h, 0.7, rng)
        vals += [st["min"], st["max"]]
    ax.set_xticks(xs)
    ax.set_xticklabels([r[1] for r in rows])
    ax.set_title(SCENARIO_LABEL.get(scenario, scenario), fontsize=8.5)
    style_y(ax, linear, vals)
    fig.tight_layout()
    for ext in ("pdf", "png"):
        fig.savefig(outdir / f"scenario-{scenario}.{ext}", dpi=200)
    plt.close(fig)


CAPTIONS = {
    "small-A-c1": "small base, 1 file added",
    "small-c1-cN": "small base, 19 layers apart",
    "large-A-c1": "large base, 1 file added",
    "large-C-D": "large base, 100 files rewritten",
}


def plot_all(data, outdir, linear):
    scenarios = [s for s, _ in SCENARIOS if any((b[0], s) in data for b in BACKENDS)]
    if not scenarios:
        return
    present = [b for b in BACKENDS if any((b[0], s) in data for s in scenarios)]
    n = len(scenarios)
    fig, axes = plt.subplots(1, n, figsize=(3.1 * n, 3.4), sharey=True)
    axes = np.atleast_1d(axes)
    rng = np.random.default_rng(0)
    allvals = [v for (b, s), st in data.items() for v in (st["min"], st["max"])]
    for i, (ax, s) in enumerate(zip(axes, scenarios)):
        for bi, (b, lab, c, h) in enumerate(present):
            if (b, s) in data:
                draw_bar(ax, bi, data[(b, s)], c, h, 0.72, rng, dots=False, label=False)
        ax.set_xticks([])
        ax.set_xlim(-0.6, len(present) - 0.4)
        style_y(ax, linear, allvals)
        if i:
            ax.set_ylabel("")
            ax.tick_params(axis="y", labelleft=False)
        ax.set_xlabel(f"({chr(97 + i)}) {CAPTIONS.get(s, s)}", fontweight="bold",
                      fontsize=10, labelpad=8)
    handles = [plt.Rectangle((0, 0), 1, 1, facecolor=c, edgecolor="#333333",
                             linewidth=0.8) for _, _, c, _ in present]
    fig.legend(handles, [p[1] for p in present], ncol=len(present), loc="upper center",
               frameon=False, bbox_to_anchor=(0.5, 1.02), fontsize=11,
               handlelength=1.6, columnspacing=2.0)
    fig.tight_layout(rect=(0, 0, 1, 0.92), w_pad=0.6)
    for ext in ("pdf", "png"):
        fig.savefig(outdir / f"all-scenarios.{ext}", dpi=200, bbox_inches="tight")
    plt.close(fig)


def write_csv(data, outdir):
    with open(outdir / "summary.csv", "w", newline="") as f:
        w = csv.writer(f)
        w.writerow(["backend", "scenario", "runs", "median_ms", "mean_ms",
                    "stddev_ms", "min_ms", "max_ms"])
        for b, _, _, _ in BACKENDS:
            for s, _ in SCENARIOS:
                if (b, s) in data:
                    st = data[(b, s)]
                    w.writerow([b, s, st["n"], f"{st['median']:.2f}",
                                f"{st['mean']:.2f}", f"{st['stddev']:.2f}",
                                f"{st['min']:.2f}", f"{st['max']:.2f}"])


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--indir", default="/mydata/baselines", type=Path)
    ap.add_argument("--outdir", default="figures", type=Path)
    ap.add_argument("--linear", action="store_true", help="linear y axis (default: log)")
    args = ap.parse_args()

    data = load(args.indir)
    if not data:
        sys.exit(f"no <backend>-<scenario>.json files found in {args.indir}")
    args.outdir.mkdir(parents=True, exist_ok=True)

    expected = {(b[0], s[0]) for b in BACKENDS for s in SCENARIOS}
    for missing in sorted(expected - set(data)):
        print(f"warning: missing results for {missing[0]} / {missing[1]}", file=sys.stderr)

    for s, _ in SCENARIOS:
        plot_scenario(data, s, args.outdir, args.linear)
    plot_all(data, args.outdir, args.linear)
    write_csv(data, args.outdir)
    print(f"wrote figures and summary.csv to {args.outdir}/")


if __name__ == "__main__":
    main()