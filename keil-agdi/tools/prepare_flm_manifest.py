"""Extract the selected Keil FLM configuration into a small AGDI sidecar."""

from __future__ import annotations

import argparse
import pathlib
import re
import tempfile
import xml.etree.ElementTree as ET

REGISTRY_PATTERN = re.compile(
    r"-FD([0-9A-Fa-f]+)\s+-FC([0-9A-Fa-f]+).*?"
    r"-FF0([^\s()]+).*?-FS([0-9A-Fa-f]+)\s+-FL([0-9A-Fa-f]+).*?"
    r"-FP0\(([^)]+\.FLM)\)", re.IGNORECASE,
)


def _target_cpu(project: pathlib.Path):
    root = ET.parse(project).getroot()
    cpu = root.findtext(".//Target/TargetOption/TargetCommonOption/Cpu") or ""
    clock_match = re.search(r"CLOCK\((\d+)\)", cpu, re.IGNORECASE)
    core_match = re.search(r'CPUTYPE\("Cortex-M([^"\)]+)', cpu, re.IGNORECASE)
    clock_hz = int(clock_match.group(1)) if clock_match else 0
    core_name = core_match.group(1).upper() if core_match else ""
    core_map = {"0": 0, "0+": 1, "3": 3, "4": 4, "7": 7,
                "23": 23, "33": 33, "35P": 35, "55": 55, "85": 85}
    return clock_hz, core_map.get(core_name, 0), cpu


def _registry_entry(option: pathlib.Path):
    root = ET.parse(option).getroot()
    candidates = []
    for entry in root.findall(".//TargetDriverDllRegistry/SetRegEntry"):
        name = entry.findtext("Name") or ""
        match = REGISTRY_PATTERN.search(name)
        if match:
            candidates.append(match)
    if not candidates:
        raise RuntimeError(f"no selected FLM metadata found in {option}")
    # Common Cortex drivers mirror the active Flash Download list.  Some retain
    # a smaller adapter-specific FC scratch value; use the largest declared RAM
    # capacity for the same selected FLM (the original elaphure/CMSIS entries in
    # this fixture both carry the pack's 0x8000 value).
    return max(candidates, key=lambda item: int(item.group(2), 16))


def _resolve_flm(keil: pathlib.Path, file_name: str):
    roots = [keil / "ARM" / "PACK", keil / "ARM" / "Flash"]
    matches = []
    for root in roots:
        if root.exists():
            matches.extend(root.rglob(file_name))
    if not matches:
        raise FileNotFoundError(f"{file_name} below {roots}")
    return sorted(matches, key=lambda path: str(path).lower())[-1].resolve()


def prepare_manifest(project: pathlib.Path, keil: pathlib.Path,
                     output: pathlib.Path | None = None):
    project = project.resolve()
    option = project.with_suffix(".uvoptx")
    match = _registry_entry(option)
    ram_start, ram_size, file_name, flash_start, flash_size, pack_ref = match.groups()
    if not file_name.lower().endswith(".flm"):
        file_name += ".FLM"
    flm = _resolve_flm(keil.resolve(), pathlib.PureWindowsPath(file_name).name)
    clock_hz, target_core, cpu = _target_cpu(project)
    output = output or pathlib.Path(tempfile.gettempdir()) / "EspDapAgdi.algorithm.cfg"
    values = {
        "path": str(flm),
        "name": flm.name,
        "pack_ref": pack_ref,
        "flash_start": f"0x{int(flash_start, 16):08X}",
        "flash_size": f"0x{int(flash_size, 16):08X}",
        "ram_start": f"0x{int(ram_start, 16):08X}",
        "ram_size": f"0x{int(ram_size, 16):08X}",
        # 0xFFFFFFFF tells the node to derive R9/static-base from the ELF.
        "rw_base": "0xFFFFFFFF",
        "clock_hz": str(clock_hz),
        "target_core": str(target_core),
        "abi_flags": "0x00000001",
        "cpu": cpu,
    }
    output.parent.mkdir(parents=True, exist_ok=True)
    output.write_text("".join(f"{key}={value}\n" for key, value in values.items()),
                      encoding="utf-8")
    return output, values


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("project", type=pathlib.Path)
    parser.add_argument("--keil", type=pathlib.Path, default=pathlib.Path(r"F:\Keil_v5"))
    parser.add_argument("--output", type=pathlib.Path)
    args = parser.parse_args()
    output, values = prepare_manifest(args.project, args.keil, args.output)
    print(output)
    print(values["path"])


if __name__ == "__main__":
    main()
