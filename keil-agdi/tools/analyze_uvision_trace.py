"""Extract and verify the latest real µVision AGDI flash session."""

from __future__ import annotations

import argparse
import pathlib
import re

ORDER = [
    "DllUv3Cap enter code=2",
    "DllUv3Cap enter code=100",
    "EnumUvARM7 code=2",
    "AG_Init AG_INITCALLBACK",
    "AG_Init AG_INITFEATURES",
    "FLASH AG_INITFLASHLOAD",
    "FLASH AG_STARTFLASHLOAD",
    "FLASH AG_CB_GETFLASHPARAM",
    "FLASH PARAM",
    "FLASH algorithm manifest",
    "ALGO_DECLARE",
    "ALGO_CACHE result=UPLOADED",
    "FLASH_BEGIN",
    "FLASH_DATA",
    "FLASH_END result",
    "FLASH transaction completion result=0",
    "AG_Init enter code=0x040C",
]


def extract_latest_session(text: str):
    lines = text.splitlines()
    flash_indices = [i for i, line in enumerate(lines) if "FLASH AG_STARTFLASHLOAD" in line]
    if not flash_indices:
        raise AssertionError("AG_STARTFLASHLOAD was not observed")
    flash_index = flash_indices[-1]
    starts = [i for i in range(flash_index + 1) if "DllUv3Cap enter code=2" in lines[i]]
    if not starts:
        raise AssertionError("session start was not observed")
    start = starts[-1]
    ends = [i for i in range(flash_index, len(lines)) if "AG_Init enter code=0x040C" in lines[i]]
    end = ends[0] if ends else len(lines) - 1
    return lines[start:end + 1]


def analyze(trace_path: pathlib.Path, output_path: pathlib.Path | None = None):
    session = extract_latest_session(trace_path.read_text(encoding="utf-8", errors="replace"))
    position = -1
    for token in ORDER:
        position = next(
            (i for i in range(position + 1, len(session)) if token in session[i]), -1
        )
        if position < 0:
            raise AssertionError(f"missing or out-of-order trace token: {token}")

    forbidden = ["AG_MemAcc code=0x0A", "AG_MemAcc code=0x0B", "AG_MemAcc code=0x0C"]
    for token in forbidden:
        if any(token in line for line in session):
            raise AssertionError(f"unexpected Keil-driven flash memory operation: {token}")

    parameter_line = next(line for line in session if "FLASH PARAM" in line)
    match = re.search(
        r"start=0x([0-9A-Fa-f]+) many=(\d+) image=([0-9A-Fa-f]+) ActSize=(\d+) Stop=(\d+)",
        parameter_line,
    )
    if not match:
        raise AssertionError("invalid FLASHPARM trace")
    result = {
        "start": int(match.group(1), 16),
        "many": int(match.group(2)),
        "act_size": int(match.group(4)),
        "stop": int(match.group(5)),
        "session": session,
    }
    if result["many"] <= 0 or result["act_size"] < result["many"] or result["stop"] != 0:
        raise AssertionError(result)

    if output_path:
        output_path.parent.mkdir(parents=True, exist_ok=True)
        output_path.write_text("\n".join(session) + "\n", encoding="utf-8")
    return result


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("trace", type=pathlib.Path)
    parser.add_argument("--output", type=pathlib.Path)
    args = parser.parse_args()
    result = analyze(args.trace, args.output)
    print(
        f"PASS: real uVision FLM callback order; "
        f"start=0x{result['start']:08X}, bytes={result['many']}"
    )


if __name__ == "__main__":
    main()
