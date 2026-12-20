# SPDX-License-Identifier: Apache-2.0
"""Build the residency archive or stage all pinned gateway policies beside a binary."""

import argparse
from contextlib import ExitStack
import hashlib
import io
import os
from pathlib import Path
import stat
import tarfile
import tempfile


RESIDENCY_INPUTS = (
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
VERTICAL_INPUTS = (
    (
        "packs/verticals/carbon_brsr.json",
        "2469bdc934cdac84d862acf85963889db00adf924d9209a3f1953b6b0f24f012",
    ),
    (
        "packs/verticals/defense_itar.json",
        "b224f158a2c01a960da5c256978ec779bf97767a1860a76e61947c1d12419a29",
    ),
    (
        "packs/verticals/education_ferpa.json",
        "67fad89602578ea42165400d304376ca6f8c7d2bde322f19ab3547b485e19612",
    ),
    (
        "packs/verticals/finance_rbi.json",
        "08d62e661c549f412d62fe4f11a7d0c3767f63d42fa34aebfeec6a685238bc2f",
    ),
    (
        "packs/verticals/halal_bpjph.json",
        "fc7102f9a44f065f24d3b529517130d60eb9fb4f419769695be7e895ed31a2e3",
    ),
    (
        "packs/verticals/healthcare_phi.json",
        "82d48215455fde9c9e44f469a0e1cdecf1e7ea17cbf59317dd2da1de59045767",
    ),
    (
        "packs/verticals/legal_privilege.json",
        "3e9236429727eabff244685b260f326188d0937ae3a3569c62a312e3d9e9d424",
    ),
)
EMISSION_INPUTS = (
    (
        "packs/emissions/emission_factors_synthetic.json",
        "098f9675668cb40fff179dad5670a234af453c1725170ef57af9ce866ca7fb99",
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


def bundle_members(root, inputs):
    members = []
    sums = []
    root_fd = os.open(root, DIRECTORY_FLAGS)
    try:
        for name, pin in inputs:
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


def stage_release(output, members):
    if output.is_symlink():
        raise ValueError("expected a local release directory")
    packs = output / "packs"
    profiles = {path: data for path, data in members if path.startswith("packs/")}
    with tempfile.TemporaryDirectory(dir=output) as scratch:
        staged = Path(scratch) / "packs"
        staged.mkdir()
        for folder in ("residency", "verticals", "emissions"):
            directory = staged / folder
            directory.mkdir()
            directory.chmod(0o755)
        for path, data in profiles.items():
            target = Path(scratch) / path
            target.write_bytes(data)
            target.chmod(0o644)
        staged.chmod(0o755)
        # Reserve the name first. POSIX rename can replace an existing empty directory.
        try:
            packs.mkdir(mode=0o700)
        except FileExistsError:
            verify_staged(output, profiles)
            return
        staged.rename(packs)


def verify_staged(output, profiles):
    # A rebuild may reuse a matching inventory. Never overwrite operator files.
    root_fd = os.open(output, DIRECTORY_FLAGS)
    try:
        for path, data in profiles.items():
            if read_input(root_fd, path) != data:
                raise ValueError(f"{path}: stale profile, use an empty release directory")
    finally:
        os.close(root_fd)
    parent = output / "packs"
    expected = {output / path for path in profiles}
    directories = {path.parent for path in expected}
    if set(parent.iterdir()) != directories or {p for d in directories for p in d.iterdir()} != expected:
        raise ValueError("unexpected entries in release packs, use an empty release directory")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--stage", action="store_true", help="install into an existing release directory")
    parser.add_argument("output", type=Path, metavar="OUTPUT")
    args = parser.parse_args()
    try:
        root = Path(__file__).resolve().parent.parent
        if args.stage:
            stage_release(args.output, bundle_members(root, RESIDENCY_INPUTS + VERTICAL_INPUTS + EMISSION_INPUTS))
        else:
            write_bundle(args.output, bundle_members(root, RESIDENCY_INPUTS))
    except (OSError, ValueError) as exc:
        parser.exit(1, f"{parser.prog}: {exc}\n")


if __name__ == "__main__":
    main()
