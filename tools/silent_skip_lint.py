import subprocess
import sys
import tempfile
from pathlib import Path


def main() -> int:
    tracked = subprocess.run(["git", "ls-files", "*.go"], capture_output=True, text=True, check=True).stdout.split()
    paths = [path for path in tracked if not path.endswith("_test.go")]
    with tempfile.TemporaryDirectory() as scratch:
        binary = str(Path(scratch) / "silentskip")
        subprocess.run(["go", "build", "-o", binary, "."], cwd=Path(__file__).parent / "silentskip", check=True)
        reported = subprocess.run([binary, *paths], capture_output=True, text=True, check=True).stdout.split()
    if reported:
        print("\n".join(f"{where}: a branch whose only statement is a bare return skips without saying why; "
                        "say it by returning the outcome to the caller (a `why:` line is accepted only in an http handler and in clients/go)" for where in reported))
        print(f"SILENT SKIP RED: {len(reported)} silent skip(s)")
        return 1
    print("SILENT SKIP GREEN: every skip in every Go file says why")
    return 0


if __name__ == "__main__":
    sys.exit(main())
