"""Writes the docker-compose.yml of a release archive.

    python3 scripts/release/compose.py docker-compose.yml IMAGE > out.yml

It is the repository's docker-compose.yml with the bot taken from IMAGE
(the one loaded from the archive, or pulled from ghcr.io) instead of being
built from the sources: the build mapping of the bot service is replaced
by an image line. It fails loudly when the file no longer looks as
expected, rather than writing a compose file that builds.
"""
import sys


def main(src, image):
    lines = open(src, encoding="utf-8").read().replace("\r\n", "\n").split("\n")
    out, service, replaced, i = [], None, False, 0
    while i < len(lines):
        line = lines[i]
        if line.startswith("  ") and not line.startswith("   ") and line.strip().endswith(":"):
            service = line.strip()[:-1]
        if service == "bot" and line == "    build:":
            out.append(f"    image: {image}")
            i += 1
            while i < len(lines) and lines[i].startswith("      "):
                i += 1
            replaced = True
            continue
        out.append(line)
        i += 1
    if not replaced:
        sys.exit(f"{src}: no build mapping of the bot service")
    text = "\n".join(out)
    if "dockerfile:" in text:
        sys.exit(f"{src}: a build is left")
    sys.stdout.buffer.write(text.encode("utf-8"))


if __name__ == "__main__":
    if len(sys.argv) != 3:
        sys.exit(__doc__)
    main(sys.argv[1], sys.argv[2])
