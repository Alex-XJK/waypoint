#!/usr/bin/env python3
"""Plot hyperfine results for the Waypoint blame benchmark.

Reads <indir>/<backend>.json (hyperfine --export-json files) for
  waypoint   Waypoint blame
  git-fast   git baseline (git init + fast-import + log -p); drawn as "git"
  git        optional per-step git baseline (many git launches)
and <indir>/git-fast.timing (the helper's internal phase timers, one line per
phase per invocation, warmup included), and writes:
  blame-plain.{pdf,png}       one bar per backend: median, whiskers = min..max
  blame-breakdown.{pdf,png}   same, but the git bar is split into its phases
  blame-summary.csv           the statistics behind the figures

Bar height is always the median of the hyperfine times. In the breakdown figure
the git bar is stacked from the median of each timed phase (init, mount views,
fast-import, log) plus "other", which is median(total) - sum(phase medians):
process start, reading the target, building the stream, cleanup, process exit.
The breakdown figure uses a linear y axis (a stacked bar has no meaning on a
log axis, where the lowest segments fall below the axis floor).

Usage:
  python3 plot_blame.py --indir /mydata/blame-baselines --outdir figures
  python3 plot_blame.py --log        # log y axis for the plain figure
  python3 plot_blame.py --dots       # draw every run as a dot (plain figure)
"""
import argparse
import csv
import json
import sys
from pathlib import Path

import matplotlib

matplotlib.use("Agg")
import matplotlib.colors as mcolors  # noqa: E402
import matplotlib.pyplot as plt  # noqa: E402
import numpy as np  # noqa: E402

# key (file stem), label, colour, hatch
BACKENDS = [
    ("waypoint", "FlashEnv", "#3B73C9", ""),
    ("git-fast", "git", "#FF5A36", ""),
    ("git", "git (per-step)", "#FF5A36", "///"),
]
BREAKDOWN_BACKEND = "git-fast"  # the backend with a .timing file

# (timing key, legend label), in execution order = bottom to top of the stack
PHASES = [
    ("init_time", "git init"),
    ("fast_mount_total", "mount views"),
    ("fast_import_time", "git fast-import"),
    ("fast_log_time", "git log -p"),
]
OTHER_LABEL = "other"
OTHER_COLOR = "#D0D0D0"

plt.rcParams.update(
    {
        "pdf.fonttype": 42,
        "ps.fonttype": 42,
        "font.size": 10,
        "axes.labelsize": 11,
        "xtick.labelsize": 10,
        "ytick.labelsize": 10,
        "axes.spines.top": False,
        "axes.spines.right": False,
        "axes.linewidth": 0.8,
        "grid.color": "#d9d9d9",
        "grid.linewidth": 0.8,
    }
)


def lighten(color, amt):
    r, g, b = mcolors.to_rgb(color)
    return (r + (1 - r) * amt, g + (1 - g) * amt, b + (1 - b) * amt)


def darken(color, factor):
    r, g, b = mcolors.to_rgb(color)
    return (r * factor, g * factor, b * factor)


def luminance(color):
    r, g, b = mcolors.to_rgb(color)
    return 0.299 * r + 0.587 * g + 0.114 * b


def fmt_ms(v):
    if v >= 1000:
        return f"{v / 1000:.2f} s"
    if v >= 100:
        return f"{v:.0f} ms"
    if v >= 10:
        return f"{v:.1f} ms"
    return f"{v:.2f} ms"


def load_phases(path, n_measured):
    """{timing key: median ms over the measured runs}, or None.

    Each invocation appends one line per phase, in order, warmup invocations
    first. The last n_measured values of each key are the measured runs.
    """
    if not path.exists():
        return None
    vals = {}
    for line in path.read_text().splitlines():
        parts = line.split()
        if len(parts) != 2:
            continue
        try:
            vals.setdefault(parts[0], []).append(float(parts[1]))
        except ValueError:
            pass
    out = {}
    for key, _ in PHASES:
        v = vals.get(key, [])
        if len(v) < n_measured:
            print(f"warning: {path.name}: {key} has {len(v)} values, expected at "
                  f"least {n_measured}; no breakdown", file=sys.stderr)
            return None
        if len(v) == n_measured:
            print(f"warning: {path.name}: {key} has no extra (warmup) value; "
                  f"using all {n_measured}", file=sys.stderr)
        out[key] = float(np.median(v[-n_measured:]))
    return out


def load(indir):
    data = {}
    for key, _, _, _ in BACKENDS:
        f = indir / f"{key}.json"
        if not f.exists():
            if key != "git":  # per-step git is optional
                print(f"warning: missing {f}", file=sys.stderr)
            continue
        r = json.loads(f.read_text())["results"][0]
        if any(code != 0 for code in r["exit_codes"]):
            print(f"warning: {f.name} has non-zero exit codes", file=sys.stderr)
        times = np.array(r["times"]) * 1000.0
        st = {
            "n": len(times),
            "median": float(np.median(times)),
            "mean": float(np.mean(times)),
            "stddev": float(r["stddev"] * 1000.0),
            "min": float(times.min()),
            "max": float(times.max()),
            "times": times,
            "phases": None,
            "other": None,
        }
        if key == BREAKDOWN_BACKEND:
            phases = load_phases(indir / f"{key}.timing", len(times))
            if phases is not None:
                total = sum(phases.values())
                if total > st["median"]:
                    print(f"warning: phase medians ({total:.2f} ms) exceed the "
                          f"median total ({st['median']:.2f} ms)", file=sys.stderr)
                st["phases"] = phases
                st["other"] = max(st["median"] - total, 0.0)
        data[key] = st
    return data


def whiskers(ax, x, st):
    med = st["median"]
    ax.errorbar(x, med, yerr=[[med - st["min"]], [st["max"] - med]], fmt="none",
                ecolor="#333333", capsize=3, linewidth=1.0, zorder=4)


def median_label(ax, x, st):
    ax.annotate(fmt_ms(st["median"]), (x, st["max"]), xytext=(0, 3),
                textcoords="offset points", ha="center", va="bottom", fontsize=9)


def style_y(ax, log, lo, hi):
    ax.set_ylabel("time per blame (ms)")
    ax.set_axisbelow(True)
    ax.grid(axis="y", zorder=0)
    if log:
        ax.set_yscale("log")
        ax.set_ylim(lo / 2.5, hi * 3)
    else:
        ax.set_ylim(0, hi * 1.15)


def save(fig, outdir, name):
    for ext in ("pdf", "png"):
        fig.savefig(outdir / f"{name}.{ext}", dpi=200, bbox_inches="tight")
    plt.close(fig)


def plot_plain(data, outdir, log, dots):
    rows = [b for b in BACKENDS if b[0] in data]
    if not rows:
        return
    fig, ax = plt.subplots(figsize=(1.0 + 0.9 * len(rows), 2.9))
    rng = np.random.default_rng(0)
    for x, (key, label, color, hatch) in enumerate(rows):
        st = data[key]
        ax.bar(x, st["median"], 0.7, color=color, hatch=hatch, edgecolor="#333333",
               linewidth=0.8, zorder=2)
        whiskers(ax, x, st)
        if dots:
            jit = rng.uniform(-0.17, 0.17, size=len(st["times"]))
            ax.scatter(x + jit, st["times"], s=4, color="black", alpha=0.4,
                       zorder=5, linewidths=0)
        median_label(ax, x, st)
    ax.set_xticks(range(len(rows)))
    ax.set_xticklabels([r[1] for r in rows])
    ax.set_xlim(-0.6, len(rows) - 0.4)
    style_y(ax, log, min(d["min"] for d in data.values()),
            max(d["max"] for d in data.values()))
    fig.tight_layout()
    save(fig, outdir, "blame-plain")


def plot_breakdown(data, outdir):
    if BREAKDOWN_BACKEND not in data or data[BREAKDOWN_BACKEND]["phases"] is None:
        print("note: no phase timings for the git backend; skipping the breakdown "
              "figure", file=sys.stderr)
        return
    rows = [b for b in BACKENDS if b[0] in ("waypoint", BREAKDOWN_BACKEND) and b[0] in data]
    git_color = next(b[2] for b in BACKENDS if b[0] == BREAKDOWN_BACKEND)
    seg_colors = {
        "init_time": lighten(git_color, 0.78),
        "fast_mount_total": lighten(git_color, 0.55),
        "fast_import_time": git_color,
        "fast_log_time": darken(git_color, 0.68),
    }
    hi = max(data[b[0]]["max"] for b in rows)
    fig, ax = plt.subplots(figsize=(4.6, 3.0))
    edge = dict(edgecolor="#333333", linewidth=0.8, zorder=2)
    for x, (key, label, color, hatch) in enumerate(rows):
        st = data[key]
        if key == BREAKDOWN_BACKEND:
            bottom = 0.0
            segs = [(k, st["phases"][k], seg_colors[k]) for k, _ in PHASES]
            segs.append(("other", st["other"], OTHER_COLOR))
            for k, val, c in segs:
                if val <= 0:
                    continue
                ax.bar(x, val, 0.7, bottom=bottom, color=c,
                       hatch="///" if k == "other" else "", **edge)
                if val >= 0.07 * hi:
                    ax.text(x, bottom + val / 2, f"{val:.1f}", ha="center",
                            va="center", fontsize=8,
                            color="white" if luminance(c) < 0.5 else "black",
                            zorder=6)
                bottom += val
        else:
            ax.bar(x, st["median"], 0.7, color=color, **edge)
        whiskers(ax, x, st)
        median_label(ax, x, st)
    ax.set_xticks(range(len(rows)))
    ax.set_xticklabels([r[1] for r in rows])
    ax.set_xlim(-0.6, len(rows) - 0.4)
    style_y(ax, False, 0, hi)

    handles, labels = [], []
    for k, lab in reversed(PHASES):  # top of the stack first
        handles.append(plt.Rectangle((0, 0), 1, 1, facecolor=seg_colors[k],
                                     edgecolor="#333333", linewidth=0.8))
        labels.append(lab)
    handles.insert(0, plt.Rectangle((0, 0), 1, 1, facecolor=OTHER_COLOR,
                                    edgecolor="#333333", linewidth=0.8, hatch="///"))
    labels.insert(0, OTHER_LABEL)
    # legend order: other (top of stack), log, fast-import, mount, init
    ax.legend(handles, labels, loc="center left", bbox_to_anchor=(1.02, 0.5),
              frameon=False, fontsize=8.5, handlelength=1.4)
    fig.tight_layout()
    save(fig, outdir, "blame-breakdown")


def write_csv(data, outdir):
    with open(outdir / "blame-summary.csv", "w", newline="") as f:
        w = csv.writer(f)
        w.writerow(["backend", "runs", "median_ms", "mean_ms", "stddev_ms", "min_ms",
                    "max_ms"] + [k + "_median_ms" for k, _ in PHASES] + ["other_ms"])
        for key, _, _, _ in BACKENDS:
            if key not in data:
                continue
            st = data[key]
            row = [key, st["n"], f"{st['median']:.2f}", f"{st['mean']:.2f}",
                   f"{st['stddev']:.2f}", f"{st['min']:.2f}", f"{st['max']:.2f}"]
            if st["phases"] is not None:
                row += [f"{st['phases'][k]:.3f}" for k, _ in PHASES]
                row.append(f"{st['other']:.3f}")
            else:
                row += [""] * (len(PHASES) + 1)
            w.writerow(row)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--indir", default="/mydata/blame-baselines", type=Path)
    ap.add_argument("--outdir", default="figures", type=Path)
    ap.add_argument("--log", action="store_true", help="log y axis for the plain figure")
    ap.add_argument("--dots", action="store_true", help="draw every run on the plain figure")
    args = ap.parse_args()

    data = load(args.indir)
    if not data:
        sys.exit(f"no <backend>.json files found in {args.indir}")
    args.outdir.mkdir(parents=True, exist_ok=True)

    plot_plain(data, args.outdir, args.log, args.dots)
    plot_breakdown(data, args.outdir)
    write_csv(data, args.outdir)
    print(f"wrote blame-plain, blame-breakdown and blame-summary.csv to {args.outdir}/")


if __name__ == "__main__":
    main()