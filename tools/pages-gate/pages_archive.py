"""Compare a Pages tar with the sealed file manifest without extracting it."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import sys
import tarfile

import pages_gate as gate

ARCHIVE_LIMIT = gate.ARTIFACT_LIMIT + gate.MANIFEST_LIMIT + (gate.FILE_LIMIT + 1) * 4096


def verify_entries(source, files):
    remaining = dict(files)
    seen = set()
    with tarfile.open(fileobj=source, mode='r:') as archive:
        for entry in archive:
            name = entry.name.removeprefix('./')
            key = name.casefold()
            gate.require(key not in seen and len(seen) <= gate.FILE_LIMIT, 'Repeated or excess tar entries')
            seen.add(key)
            if entry.isdir():
                gate.require(entry.size == 0 and (name == '.' or (
                    len(name) <= 240 and len(name.split('/')) <= 12
                    and re.fullmatch(r'[A-Za-z0-9_./-]+', name)
                    and all(part and not part.startswith('.') for part in name.split('/'))
                )), 'Invalid tar directory')
                continue
            expected = remaining.pop(name, None)
            gate.require(entry.type in (tarfile.REGTYPE, tarfile.AREGTYPE)
                and expected is not None and entry.size == expected['bytes'], 'Tar file set or size differs')
            digest = hashlib.sha256()
            with archive.extractfile(entry) as content:
                for chunk in iter(lambda: content.read(65536), b''):
                    digest.update(chunk)
            gate.require(digest.hexdigest() == expected['sha256'], 'Tar file digest differs')
        end = archive.offset
    gate.require(not remaining, 'Tar files are missing')
    source.seek(end)
    footer = source.read(tarfile.RECORDSIZE * 2 + 1)
    gate.require(2 * tarfile.BLOCKSIZE <= len(footer) <= tarfile.RECORDSIZE * 2
        and len(footer) % tarfile.BLOCKSIZE == 0 and not any(footer), 'Invalid tar end padding')
    return len(files)


def verify(path, raw_manifest, expected_digest):
    gate.require(gate.hex_value(expected_digest, 64) and gate.digest(raw_manifest) == expected_digest,
        'Trusted build manifest digest differs')
    manifest = gate.decode(raw_manifest, gate.MANIFEST_LIMIT)
    gate.exact_fields(manifest, ['schema', 'deploymentRecordSha256', 'scope', 'files'])
    gate.require(type(manifest['files']) is dict, 'Invalid file manifest')
    files = {**manifest['files'], gate.MANIFEST: {'bytes': len(raw_manifest), 'sha256': expected_digest}}
    before = gate.ordinary(path)
    gate.require(before.st_size <= ARCHIVE_LIMIT, 'Pages tar byte limit exceeded')
    with path.open('rb') as source:
        gate.require(gate.signature(os.fstat(source.fileno())) == gate.signature(before), 'Tar changed before reading')
        count = verify_entries(source, files)
        after = os.fstat(source.fileno())
    gate.require(gate.signature(before) == gate.signature(after) == gate.signature(path.lstat()),
        'Tar changed while reading')
    return count


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--archive', type=Path, required=True)
    parser.add_argument('--site', type=Path, required=True)
    parser.add_argument('--manifest-sha256', required=True)
    args = parser.parse_args()
    try:
        manifest = gate.read_small(args.site / gate.MANIFEST, gate.MANIFEST_LIMIT)
        files = verify(args.archive, manifest, args.manifest_sha256)
        print(json.dumps({'status': 'PASS', 'files': files, 'manifestSha256': args.manifest_sha256}))
        return 0
    except (gate.Refused, OSError, tarfile.TarError, EOFError) as error:
        print(json.dumps({'status': 'REFUSED', 'reason': type(error).__name__}), file=sys.stderr)
        return 1


if __name__ == '__main__':
    sys.exit(main())
