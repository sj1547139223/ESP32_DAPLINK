"""Create a disposable µVision project copy configured for EspDapAgdi.dll."""

from __future__ import annotations

import argparse
import os
import pathlib
import shutil
import stat
import xml.etree.ElementTree as ET

DRIVER = r"ESP-DAP\EspDapAgdi.dll"


def patch_xml(path: pathlib.Path):
    tree = ET.parse(path)
    root = tree.getroot()
    changed = []
    for element in root.iter():
        tag = element.tag.split("}")[-1]
        if tag in {"pMon", "Flash2", "Driver"}:
            element.text = DRIVER
            changed.append(tag)
        elif tag == "DriverSelection":
            element.text = "-1"
    tree.write(path, encoding="utf-8", xml_declaration=True)
    return changed


def remove_readonly(function, path, _error):
    os.chmod(path, stat.S_IWRITE)
    function(path)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("project", type=pathlib.Path)
    parser.add_argument("destination", type=pathlib.Path)
    args = parser.parse_args()

    source_project = args.project.resolve()
    source_dir = source_project.parent
    destination = args.destination.resolve()
    if destination.exists():
        shutil.rmtree(destination, onexc=remove_readonly)
    shutil.copytree(source_dir, destination)

    copied_project = destination / source_project.name
    changed = patch_xml(copied_project)
    option = copied_project.with_suffix(".uvoptx")
    if option.exists():
        changed.extend(patch_xml(option))
    if "pMon" not in changed or "Flash2" not in changed:
        raise RuntimeError(f"driver fields missing: {changed}")

    axf = destination / "ld" / "ld.axf"
    if not axf.exists():
        raise FileNotFoundError(axf)
    print(copied_project)


if __name__ == "__main__":
    main()
