package pigplanmode

import "testing"

func TestIsSafeBashCommandAllowsReadOnlyAndRejectsMutation(t *testing.T) {
	for _, command := range []string{
		"git status --short && git diff --check",
		"git branch --show-current",
		"git remote get-url origin",
		"rg -n 'plan' src | head -20",
		"rg '*.ts' src",
		"rg '$value' README.md",
		"grep -i freelo AGENTS.md",
		"git grep -i freelo",
		"npm test -- --help",
		"npm run typecheck",
		"cargo test --no-run",
		"sed -n '1,20p' file.ts",
		"hostname",
		"true",
		"readlink -f link",
		"readlink -f link | cat",
		"cut -d: -f 1 file",
		"nl -ba file",
		"nl -ba -i2 file",
		"nl -i 2 file",
		"fgrep -i pattern file",
		"free -m",
		"nproc",
		"md5sum file | cut -d ' ' -f 1",
		"test -f file",
		"test -f 'file name'",
		`test -f "file name"`,
		"test -f file && readlink -f file",
		"objdump -h binary",
		"objdump -i",
		"findmnt",
		"findmnt -i",
	} {
		if !IsSafeBashCommand(command) {
			t.Fatalf("expected safe command %q", command)
		}
	}

	for _, command := range []string{
		"rm -rf build",
		"npm install",
		"echo $(rm file)",
		"git log *",
		"git log {--output=log.txt,HEAD}",
		`rg "$value" README.md`,
		"cat file > copy",
		"git status; touch file",
		"cat file & touch file",
		"find . -delete",
		"find . -exec rm {} ;",
		"npm test -i",
		"sed -i 's/a/b/' file",
		"sed -ni 's/a/b/' file",
		"sed -n 'w output' input",
		"uniq input output",
		"diff left right --output=diff.txt",
		"sort --compress-program='touch output' input",
		"sort -T /tmp input",
		"git grep --open-files-in-pager='sh -c touch output' pattern",
		"git grep -O'sh -c touch output' pattern",
		"git branch -D old",
		"git branch --unset-upstream",
		"git branch --set-upstream-to=origin/main",
		"git remote add origin url",
		"git remote update",
		"npm audit --fix",
		"npm audit fix",
		"date --set tomorrow",
		"sort input -o output",
		"tree -o output",
		"find . -fprint output",
		"fd pattern --exec touch file",
		"rg pattern --pre 'touch file'",
		"bat file --pager 'sh -c touch file'",
		"git diff --ext-diff",
		"git log --output=log.txt",
		"tsc --noEmit --incremental --tsBuildInfoFile info.tsbuildinfo",
		"tsc --noEmit --generateTrace trace",
		"go build ./cmd/app",
		"cargo build",
		"npm run build",
		"rg x || (echo bad > file)",
		"cat <<EOF",
		"unknown-command --dry-run",
		"",
		"true; rm -rf build",
		"readlink -f file > out",
		"readlink -f file && touch out",
		"cut -d: -f 1 file && touch out",
		"free -m $(printf value)",
		"md5sum $(printf file)",
		"test -f file; touch out",
		"findmnt > out",
		"test",
		"test -f",
		"test -f file ''",
		`test -f "$file"`,
		"test -d dir",
		"test -v name",
		"test -f file -o -v name",
		"hostname changed-host",
		"hostname -F hostname.txt",
	} {
		if IsSafeBashCommand(command) {
			t.Fatalf("expected blocked command %q", command)
		}
	}
}

func TestFindBlockedBashSegmentIdentifiesFirstRejectedSegment(t *testing.T) {
	if got, blocked := FindBlockedBashSegment("git status --short && git diff --cached | head -20"); blocked || got != "" {
		t.Fatalf("expected accepted command, got %q blocked=%v", got, blocked)
	}
	if got, blocked := FindBlockedBashSegment("git status --short && git reset --hard && git diff --cached | touch output"); !blocked || got != "git reset --hard" {
		t.Fatalf("expected git reset --hard, got %q blocked=%v", got, blocked)
	}
	if got, blocked := FindBlockedBashSegment("  git status --short && cat file > copy  "); !blocked || got != "git status --short && cat file > copy" {
		t.Fatalf("expected unsupported syntax blocked, got %q blocked=%v", got, blocked)
	}
	if got, blocked := FindBlockedBashSegment("   "); !blocked || got != "(empty command)" {
		t.Fatalf("expected empty command diagnostic, got %q blocked=%v", got, blocked)
	}
}
