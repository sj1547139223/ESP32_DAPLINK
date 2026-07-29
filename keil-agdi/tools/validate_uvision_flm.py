"""Run real uVision loading and transactional mock flash validation."""

from __future__ import annotations

import argparse
import ctypes
import os
import pathlib
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import xml.etree.ElementTree as ET
from ctypes import wintypes

from analyze_uvision_trace import analyze
from mock_remote_probe import MockProbeServer
from mock_flash_service import (
    CMD_ALGO_DATA, CMD_ALGO_DECLARE, CMD_ALGO_END,
    CMD_FLASH_BEGIN, CMD_FLASH_DATA, CMD_FLASH_END,
    FLASH_F_ALL, MockFlashServer, STATE_COMPLETE,
)
from prepare_flm_manifest import prepare_manifest


class ShellExecuteInfo(ctypes.Structure):
    _fields_ = [
        ("cbSize", wintypes.DWORD),
        ("fMask", wintypes.ULONG),
        ("hwnd", wintypes.HWND),
        ("lpVerb", wintypes.LPCWSTR),
        ("lpFile", wintypes.LPCWSTR),
        ("lpParameters", wintypes.LPCWSTR),
        ("lpDirectory", wintypes.LPCWSTR),
        ("nShow", ctypes.c_int),
        ("hInstApp", wintypes.HINSTANCE),
        ("lpIDList", wintypes.LPVOID),
        ("lpClass", wintypes.LPCWSTR),
        ("hkeyClass", wintypes.HKEY),
        ("dwHotKey", wintypes.DWORD),
        ("hIconOrMonitor", wintypes.HANDLE),
        ("hProcess", wintypes.HANDLE),
    ]


def run_elevated(executable: pathlib.Path, arguments, timeout_seconds=60):
    info = ShellExecuteInfo()
    info.cbSize = ctypes.sizeof(info)
    info.fMask = 0x00000040  # SEE_MASK_NOCLOSEPROCESS
    info.lpVerb = "runas"
    info.lpFile = str(executable)
    info.lpParameters = subprocess.list2cmdline([str(x) for x in arguments])
    info.lpDirectory = str(executable.parent)
    info.nShow = 0  # SW_HIDE for command-line flash validation
    if not ctypes.windll.shell32.ShellExecuteExW(ctypes.byref(info)):
        raise ctypes.WinError()
    try:
        wait = ctypes.windll.kernel32.WaitForSingleObject(
            info.hProcess, int(timeout_seconds * 1000)
        )
        if wait == 0x00000102:
            raise TimeoutError("?Vision command timed out")
    finally:
        ctypes.windll.kernel32.CloseHandle(info.hProcess)


def target_name(project: pathlib.Path):
    root = ET.parse(project).getroot()
    name = root.findtext(".//Target/TargetName")
    if not name:
        raise RuntimeError("TargetName is missing")
    return name


def main():
    repo = pathlib.Path(__file__).resolve().parents[2]
    parser = argparse.ArgumentParser()
    parser.add_argument(
        "--project",
        type=pathlib.Path,
        default=pathlib.Path(r"G:\leidatiaoguang\ld\ld\MDK-ARM\ld.uvprojx"),
    )
    parser.add_argument("--keil", type=pathlib.Path, default=pathlib.Path(r"F:\Keil_v5"))
    args = parser.parse_args()

    source_project = args.project.resolve()
    uv4 = args.keil / "UV4" / "UV4.exe"
    dll = repo / "keil-agdi" / "dist" / "EspDapAgdi.dll"
    install_dir = args.keil / "ARM" / "ESP-DAP"
    build = repo / "keil-agdi" / "build"
    fixture = build / "uvision-fixture"
    uv_output = build / "uvision-flash.log"
    requested_trace = build / "uvision-agdi.full.trace.log"
    extracted_trace = build / "uvision-agdi.trace.log"
    default_trace = pathlib.Path(tempfile.gettempdir()) / "EspDapAgdi.trace.log"

    for required in (source_project, uv4, dll):
        if not required.exists():
            raise FileNotFoundError(required)

    install_dir.mkdir(parents=True, exist_ok=True)
    shutil.copy2(dll, install_dir / dll.name)
    subprocess.run(
        [
            sys.executable,
            str(repo / "keil-agdi" / "tools" / "prepare_uvision_fixture.py"),
            str(source_project),
            str(fixture),
        ],
        check=True,
    )
    copied_project = fixture / source_project.name
    target = target_name(copied_project)
    manifest, manifest_values = prepare_manifest(copied_project, args.keil)
    algorithm_path = pathlib.Path(manifest_values["path"])
    algorithm_size = algorithm_path.stat().st_size

    for path in (uv_output, requested_trace, extracted_trace, default_trace):
        try:
            path.unlink()
        except FileNotFoundError:
            pass

    server = MockProbeServer(("127.0.0.1", 3244))
    flash_server = MockFlashServer(("127.0.0.1", 3245))
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    flash_thread = threading.Thread(target=flash_server.serve_forever, daemon=True)
    thread.start()
    flash_thread.start()
    try:
        env = os.environ.copy()
        env["ESP_DAP_AGDI_TRACE"] = str(requested_trace)
        uv_arguments = [
            "-f", str(copied_project), "-t", target, "-j0", "-o", str(uv_output)
        ]
        try:
            subprocess.run(
                [str(uv4), *uv_arguments], env=env, timeout=60, check=False
            )
        except OSError as error:
            if getattr(error, "winerror", None) != 740:
                raise
            # UV4.exe requests elevation on this installation. The existing
            # elevated ?Vision process writes to its default TEMP trace path.
            run_elevated(uv4, uv_arguments)
        deadline = time.monotonic() + 15
        trace = None
        while time.monotonic() < deadline:
            for candidate in (requested_trace, default_trace):
                if candidate.exists() and "FLASH AG_STARTFLASHLOAD" in candidate.read_text(
                    encoding="utf-8", errors="replace"
                ):
                    trace = candidate
                    break
            if trace:
                break
            time.sleep(0.2)
        if trace is None:
            raise AssertionError("uVision flash trace was not produced")
        result = analyze(trace, extracted_trace)
        flash = flash_server.flash
        if flash.state != STATE_COMPLETE:
            raise AssertionError(f"flash service state={flash.state}, events={flash.events!r}")
        if flash.start != result["start"] or len(flash.final_image) != result["many"]:
            raise AssertionError(
                f"flash service image start=0x{flash.start:08X}, size={len(flash.final_image)}"
            )
        if flash.flags != FLASH_F_ALL or not flash.final_sha256:
            raise AssertionError(f"flash flags/hash mismatch: {flash.flags:#x}")
        counts = flash.command_counts
        expected_algorithm_chunks = (algorithm_size + 1023) // 1024
        if (counts[CMD_ALGO_DECLARE], counts[CMD_ALGO_DATA], counts[CMD_ALGO_END]) != (
            1, expected_algorithm_chunks, 1
        ):
            raise AssertionError(counts)
        if len(flash.algorithm_cache) != 1 or flash.algorithm_cache_misses != 1:
            raise AssertionError(
                f"algorithm cache={len(flash.algorithm_cache)}, "
                f"misses={flash.algorithm_cache_misses}"
            )
        cached = next(iter(flash.algorithm_cache.values()))
        if cached["image"] != algorithm_path.read_bytes():
            raise AssertionError("cached FLM differs from the selected pack algorithm")
        if flash.clock_hz != int(manifest_values["clock_hz"]):
            raise AssertionError(f"clock_hz={flash.clock_hz}")
        expected_chunks = (result["many"] + 1023) // 1024
        if (counts[CMD_FLASH_BEGIN], counts[CMD_FLASH_DATA], counts[CMD_FLASH_END]) != (
            1, expected_chunks, 1
        ):
            raise AssertionError(counts)
        if flash.stats != {
            "erase_ops": 1,
            "erase_bytes": result["many"],
            "program_ops": expected_chunks,
            "program_bytes": result["many"],
            "verify_ops": 1,
            "verify_bytes": result["many"],
        }:
            raise AssertionError(flash.stats)
    finally:
        server.shutdown()
        server.server_close()
        flash_server.shutdown()
        flash_server.server_close()

    output_text = uv_output.read_text(encoding="utf-8", errors="replace")
    if "Flash Load finished" not in output_text:
        raise AssertionError(output_text)
    print(
        f"PASS: real uVision load + FLASH_BEGIN/DATA/END; target={target}, "
        f"start=0x{result['start']:08X}, bytes={result['many']}, "
        f"flm={algorithm_path.name}, flm_bytes={algorithm_size}, cache=MISS->CACHED"
    )
    print(f"Trace: {extracted_trace}")
    print(f"uVision output: {uv_output}")


if __name__ == "__main__":
    main()
