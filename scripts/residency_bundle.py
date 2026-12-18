# SPDX-License-Identifier: Apache-2.0
"""Build the pinned Core residency pack archive locally."""

import argparse
from contextlib import ExitStack
import hashlib
import io
import os
from pathlib import Path
import stat
import tarfile
import tempfile


INPUTS = (
    ("LICENSE", None),
    ("NOTICE", None),
    (
        "packs/residency/id_pdp.json",
        "f120fc23fddc4605b005c070431f23f43cb6962333a550f683db24a0bbf363ac",
    ),
    (
        "packs/residency/in_dpdp_rbi.json",
        "ce7baa2d358fae96f9f4da3aca0c991382d50fbdafe152697a0daf21e71b3076",
    ),
    (
        "packs/residency/jp_appi.json",
        "4fff0116294dbf2715857de8992f60249673c2b37e012be7597f958f6d1b0b5e",
    ),
    (
        "packs/residency/sg_pdpa_mas.json",
        "cdb73e1f7d9999bb2777abbc4e28ffc4fa66364186ea052e26d411f2eaf0d59b",
    ),
)
MAX_BYTES = 65536
DIRECTORY_FLAGS = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW


def read_input(root_fd, name):
    *parents, filename = name.split("/")
    with ExitStack() as stack:
        directory = root_fd
        for parent in parents:
            directory = os.open(parent, DIRECTORY_FLAGS, dir_fd=directory)
            stack.callback(os.close, directory)
        # Nonblocking open prevents a FIFO from hanging before its type is checked.
        flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
        fd = os.open(filename, flags, dir_fd=directory)
        with os.fdopen(fd, "rb") as source:
            info = os.fstat(source.fileno())
            if not stat.S_ISREG(info.st_mode) or not 0 < info.st_size <= MAX_BYTES:
                raise ValueError(f"{name}: expected a regular file of 1–{MAX_BYTES} bytes")
            data = source.read(MAX_BYTES + 1)
    if len(data) != info.st_size:
        raise ValueError(f"{name}: size changed during read")
    return data


def bundle_members(root):
    members = []
    sums = []
    root_fd = os.open(root, DIRECTORY_FLAGS)
    try:
        for name, pin in INPUTS:
            data = read_input(root_fd, name)
            digest = hashlib.sha256(data).hexdigest()
            if pin is not None and digest != pin:
                raise ValueError(f"{name}: SHA-256 does not match the pinned digest")
            members.append((name, data))
            sums.append(f"{digest}  {name}\n")
    finally:
        os.close(root_fd)
    return members + [("SHA256SUMS", "".join(sums).encode("ascii"))]


def write_bundle(output, members):
    with tempfile.TemporaryDirectory(dir=os.path.dirname(output) or ".") as staging:
        archive_path = Path(staging) / "bundle.tar"
        with tarfile.open(archive_path, "w", format=tarfile.USTAR_FORMAT) as archive:
            for name, data in members:
                member = tarfile.TarInfo(name)
                member.size = len(data)
                member.mode = 0o644
                archive.addfile(member, io.BytesIO(data))
        # Publish the closed archive atomically without replacing an existing path.
        os.link(archive_path, output)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", metavar="OUTPUT.tar")
    args = parser.parse_args()
    try:
        root = Path(__file__).resolve().parent.parent
        write_bundle(args.output, bundle_members(root))
    except (OSError, ValueError) as exc:
        parser.exit(1, f"{parser.prog}: {exc}\n")


if __name__ == "__main__":
    main()
