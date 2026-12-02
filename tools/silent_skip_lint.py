import subprocess
import sys
import tempfile
from pathlib import Path

sys.path.insert(0, str(Path(__file__).parent))
import comment_lint


def main() -> int:
    merge_base = comment_lint.base()
    paths = [path for path in comment_lint.changed(merge_base)
             if path.startswith("server/") and path.endswith(".go") and not path.endswith("_test.go")]
    if not paths:
        print("SILENT SKIP GREEN: no Go file changed")
        return 0
    with tempfile.TemporaryDirectory() as scratch:
        binary = str(Path(scratch) / "silentskip")
        subprocess.run(["go", "build", "-o", binary, "."], cwd=Path(__file__).parent / "silentskip", check=True)
        reported = subprocess.run([binary, *paths], capture_output=True, text=True, check=True).stdout.split()
    refused = []
    for where in reported:
        path, line_text = where.rsplit(":", 1)
        added, _ = comment_lint.hunks(merge_base, path)
        if int(line_text) in added:
            refused.append(where)
    if refused:
        print("\n".join(f"{where}: a branch whose only statement is a bare return skips without saying why; "
                        "say it, or mark the line with `why:`" for where in refused))
        print(f"SILENT SKIP RED: {len(refused)} new silent skip(s)")
        return 1
    print("SILENT SKIP GREEN: every new skip says why")
    return 0


if __name__ == "__main__":
    sys.exit(main())
