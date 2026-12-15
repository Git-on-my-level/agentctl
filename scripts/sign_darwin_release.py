#!/usr/bin/env python3
"""Sign and verify macOS release binaries. Signing identities stay in the local Keychain."""
import argparse
from pathlib import Path
import re
import ssl
import subprocess

DEVELOPER_ID_PREFIX = "Developer ID Application:"
DEVELOPER_ID_REQUIREMENT = (
    "anchor apple generic"
    " and certificate 1[field.1.2.840.113635.100.6.2.6] exists"
    " and certificate leaf[field.1.2.840.113635.100.6.1.13] exists"
)


def run(*argv, input_text=None, timeout=30):
    result = subprocess.run(argv, input=input_text, capture_output=True, text=True, timeout=timeout)
    if result.returncode:
        raise ValueError(f"{Path(argv[0]).name} failed (exit {result.returncode}): {result.stderr.strip()}")
    return result.stdout + result.stderr


def valid_identities(output):
    return {
        fingerprint: name
        for fingerprint, name in re.findall(r'^\s*\d+\) ([A-F0-9]{40}) "([^"\n]+)"\s*$', output, re.MULTILINE)
        if name.startswith(DEVELOPER_ID_PREFIX)
    }


def certificate_expirations(pem_bundle, fingerprints):
    dates = {}
    for pem in re.findall(r"-----BEGIN CERTIFICATE-----.*?-----END CERTIFICATE-----", pem_bundle, re.DOTALL):
        info = run("/usr/bin/openssl", "x509", "-noout", "-fingerprint", "-sha1", "-enddate", input_text=pem + "\n")
        fp_match = re.search(r"fingerprint=([0-9a-f:]+)", info, re.IGNORECASE)
        end_match = re.search(r"notAfter=(.+)", info)
        if fp_match and end_match:
            fingerprint = fp_match.group(1).replace(":", "").upper()
            if fingerprint in fingerprints:
                dates[fingerprint] = ssl.cert_time_to_seconds(end_match.group(1).strip())
    return dates


def choose_identity(selector, identities, expirations):
    if selector == "auto":
        if not identities:
            raise ValueError("no valid Developer ID Application identity found; use CODESIGN_IDENTITY=- only for local testing")
        if identities.keys() - expirations.keys():
            raise ValueError("could not read every valid Developer ID certificate's expiration; select a SHA-1 explicitly")
        return max(identities, key=lambda fingerprint: (expirations[fingerprint], fingerprint))

    matches = [fingerprint for fingerprint, name in identities.items()
               if selector.upper() == fingerprint or selector == name]
    if len(matches) != 1:
        raise ValueError("CODESIGN_IDENTITY must identify exactly one valid Developer ID Application identity; use its SHA-1 if the name is ambiguous")
    return matches[0]


def verify_metadata(metadata, identifier, *, developer_id):
    fields = dict(line.split("=", 1) for line in metadata.splitlines() if "=" in line)
    if fields.get("Identifier") != identifier:
        raise ValueError("signature code identifier does not match CODESIGN_IDENTIFIER")
    if developer_id:
        team_id = fields.get("TeamIdentifier", "")
        if not re.fullmatch(r"[A-Z0-9]{10}", team_id):
            raise ValueError("Developer ID signature is missing a valid TeamIdentifier")
        timestamp = fields.get("Timestamp", "").strip()
        if not timestamp or timestamp.lower() == "none" or not re.search(r"flags=0x[0-9a-f]+\([^)]*\bruntime\b", metadata):
            raise ValueError("Developer ID signature requires the hardened runtime and a secure timestamp")
        return team_id
    if fields.get("Signature") != "adhoc":
        raise ValueError("expected an ad-hoc signature")
    return ""


def verify_designated_requirement(requirements_output, identifier, team_id):
    designated = next(
        (line for line in requirements_output.splitlines() if line.strip().startswith("designated =>")),
        "",
    )
    if not designated:
        raise ValueError("Developer ID signature is missing a designated requirement")
    if f'identifier "{identifier}"' not in designated:
        raise ValueError("designated requirement does not bind CODESIGN_IDENTIFIER")
    if f"certificate leaf[subject.OU] = {team_id}" not in designated:
        raise ValueError("designated requirement does not bind TeamIdentifier")
    if "cdhash" in designated.lower():
        raise ValueError("designated requirement must not pin a per-build cdhash")


def verify_binary(binary, identifier, *, developer_id):
    verification = [] if not developer_id else ["-R=" + DEVELOPER_ID_REQUIREMENT]
    run("/usr/bin/codesign", "--verify", "--strict", "--verbose=2", *verification, str(binary))
    metadata = run("/usr/bin/codesign", "--display", "--verbose=2", str(binary))
    team_id = verify_metadata(metadata, identifier, developer_id=developer_id)
    if developer_id:
        requirements = run("/usr/bin/codesign", "--display", "-r", "-", str(binary))
        verify_designated_requirement(requirements, identifier, team_id)


def sign_and_verify(binary, identifier, selector):
    identity = "-"
    if selector != "-":
        identities = valid_identities(run("/usr/bin/security", "find-identity", "-v", "-p", "codesigning"))
        expirations = {}
        if selector == "auto" and identities:
            certificates = run("/usr/bin/security", "find-certificate", "-a", "-c", DEVELOPER_ID_PREFIX, "-p")
            expirations = certificate_expirations(certificates, identities)
        identity = choose_identity(selector, identities, expirations)

    flags = ["--timestamp=none"] if identity == "-" else ["--options", "runtime", "--timestamp"]
    run("/usr/bin/codesign", "--force", "--sign", identity, "--identifier", identifier,
        *flags, str(binary), timeout=120)
    verify_binary(binary, identifier, developer_id=identity != "-")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--identifier", required=True)
    parser.add_argument("--identity", default="auto")
    parser.add_argument("--verify-only", action="store_true")
    parser.add_argument("binary", type=Path)
    args = parser.parse_args()
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9.-]*", args.identifier):
        parser.error("invalid code identifier")
    try:
        target = args.binary.resolve()
        if args.verify_only:
            verify_binary(target, args.identifier, developer_id=args.identity != "-")
        else:
            sign_and_verify(target, args.identifier, args.identity)
    except subprocess.TimeoutExpired as exc:
        parser.exit(2, f"Darwin release signing: {Path(exc.cmd[0]).name} timed out\n")
    except (OSError, ValueError) as exc:
        parser.exit(2, f"Darwin release signing: {exc}\n")


if __name__ == "__main__":
    main()
