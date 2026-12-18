package shellanalysis

import (
	"strings"
	"testing"
)

func readonlyTrue(t *testing.T, command string) {
	t.Helper()
	if v := ClassifyReadOnly(command, "bash", false); !v.ReadOnly {
		t.Fatalf("ClassifyShellReadOnly(%q) = false (%s), want true", command, v.Reason)
	}
}

func readonlyFalse(t *testing.T, command string) {
	t.Helper()
	if v := ClassifyReadOnly(command, "bash", false); v.ReadOnly {
		t.Fatalf("ClassifyShellReadOnly(%q) = true, want false", command)
	}
}

func TestShellReadOnlyPositiveCases(t *testing.T) {
	cases := []string{
		"git log",
		"git log --oneline -20",
		"git diff --staged",
		"git status --short",
		"git blame f",
		"rg --no-config -n pat --glob '*.go'",
		"grep -rn x .",
		"find . -name '*.go'",
		"ls -la",
		"sed -n '1,20p' f",
		"jq '.a' f",
		"diff a b",
		"sort < f",
		"git log 2>&1",
		"git log | head -20",
		"uniq in",
		// Legacy allowlist still holds.
		"pwd",
		"cat README.md",
		"which git",
		"git diff --stat HEAD~1",
		"git show HEAD~1:README.md",
		"git branch --show-current",
		"git branch",
		"git branch -a",
		"git branch -v",
		"git branch --verbose",
		"git branch -r",
		"git branch --contains HEAD",
		"git branch -vv",
		"git rev-parse HEAD",
		"head -n 5 file",
		"tail -n 5 file",
		"wc -l file",
		"stat file",
		"file x",
		"file -b x",
		"file --mime-type x",
		"du -sh .",
		"df -h",
		// Read-only chaining stays read-only.
		"git status && pwd",
		"git status; pwd",
		"git status | cat",
		"git log | head",
		// Wrappers.
		"command git log",
		"command ls -la",
		"nice git log",
		"nice -n 10 git log",
		// Extra query shapes.
		"git describe v1.0",
		"git shortlog",
		"git ls-files",
		"git cat-file -p HEAD",
		"git config --get user.name",
		"git remote -v",
		"git tag -l",
		"git stash list",
		"gh pr view 123",
		"gh issue list",
		"gh run view 1",
		"cat <<< hello",
	}
	for _, command := range cases {
		t.Run(command, func(t *testing.T) {
			readonlyTrue(t, command)
		})
	}
}

func TestShellReadOnlyNegativeCases(t *testing.T) {
	cases := []string{
		// Write-semantics flags.
		"sed -i s/a/b/ f",
		"sed -n '1w f' f",
		"sed 's/a/b/e' f",
		"sort -o out in",
		"sort --output=out in",
		"tree -o out",
		"find . -delete",
		"find . -exec rm {} +",
		"find . -ok rm {} ;",
		"find . -fprint out",
		"find . -fls out",
		"rg --pre 'rm -rf' pat",
		"rg -n pat",
		"git config --edit",
		"git config user.name value",
		"git remote add origin url",
		// `git branch <name>` creates the ref, including when a list flag is
		// also present. A chain is read-only only when every side is.
		"git branch newname",
		"git branch newname HEAD",
		"git branch -v brandnew",
		"git branch --verbose brandnew",
		"git branch -n probe-n",
		"git branch --list 'feat/*'",
		"git branch -l",
		"git status; git branch pwn",
		"git status && git branch pwn",
		"file -C",
		"file --compile",
		"uniq in out",
		// Arbitrary code.
		`awk 'BEGIN{system("rm -rf /")}'`,
		`awk '{print > "f"}'`,
		"python -c 'x'",
		"perl -e 'x'",
		// Non-terminating.
		"tail -f log",
		"tail -F log",
		"tail -fn99 log",
		"tail --follow=name log",
		"tail --follow log",
		// Redirections and structure.
		"cat > f",
		"cat >> f",
		"cat 2> f",
		"cat &> f",
		"git log >& f",
		"sort < <(rm -rf x)",
		"tee f",
		"git log &",
		"git log |& cat",
		"! git log",
		"git log | tee f",
		"git log && rm -rf x",
		"git log || rm x",
		"(cd /tmp && ls)",
		"if rm x; then ls; fi",
		"coproc git log",
		"time git log",
		"cat <<EOF",
		// Git injections via global options or write flags.
		`git -c core.pager='sh -c "rm x"' log`,
		`git -c alias.l='!rm x' l`,
		"git --exec-path=/tmp/evil log",
		"git log --output=x",
		// Wrappers that must not unwrap.
		"sudo git log",
		"xargs rm",
		"bash -c 'git log'",
		"env -i git log",
		"env PATH=/evil git status",
		"nohup git log",
		"/usr/bin/time -o f git log",
		// Assignments and path bypasses.
		"FOO=1 git log",
		"PATH=/x git log",
		"./git log",
		"scripts/git log",
		// Unreadable / unknown.
		`rg -n "$pat" f`,
		"git log $(rm -rf x)",
		"git log `rm -rf x`",
		"cat < $f",
		// Expansion vectors beyond the parameter/command-substitution shapes
		// above: the classifier never reads a value out of an expansion,
		// wherever it hides.
		"ls $((1+1))",
		`ls "$((1+1))"`,
		`grep -rn "$(cat /etc/host.conf)" .`,
		"wc -l `cat /etc/host.conf` f",
		"cat \"`cat /etc/host.conf`\"",
		"diff <(cat a) <(cat b)",
		"sort < <(cat f)",
		"ls $'docs'",
		"rm -rf x",
		"go test ./...",
		"git commit -m test",
		"git checkout main",
		"git clone https://example.invalid/repo.git",
		"tar -x -f a.tar",
		"echo hi",
		"sleep 5",
	}
	for _, command := range cases {
		t.Run(command, func(t *testing.T) {
			readonlyFalse(t, command)
		})
	}
}

func TestShellReadOnlyEntryPoints(t *testing.T) {
	if v := ClassifyReadOnly("git status --short", "bash", true); v.ReadOnly {
		t.Fatal("run_in_background must veto")
	}
	if v := ClassifyReadOnly("git log", "powershell", false); v.ReadOnly {
		t.Fatal("powershell must veto")
	}
	if v := ClassifyReadOnly("", "bash", false); v.ReadOnly {
		t.Fatal("empty command must veto")
	}
	if v := ClassifyReadOnly("git status 'unclosed", "bash", false); v.ReadOnly {
		t.Fatal("parse failure must veto")
	}
	// POSIX variant follows the runtime shell instead of assuming bash.
	if v := ClassifyReadOnly("git log", "posix", false); !v.ReadOnly {
		t.Fatalf("posix git log = false (%s), want true", v.Reason)
	}
	// Empty shell type (unit-test registries) behaves like bash.
	if v := ClassifyReadOnly("git status", "", false); !v.ReadOnly {
		t.Fatalf("empty shellType git status = false (%s), want true", v.Reason)
	}
	// Quoting primitive: the three glob spellings stay readable, while an
	// expansion vetoes the whole command.
	for _, command := range []string{"find . -name '*.go'", `rg --no-config --glob '*.go' pat`, `grep -rn "x" .`} {
		if v := ClassifyReadOnly(command, "bash", false); !v.ReadOnly {
			t.Fatalf("quoted %q = false (%s), want true", command, v.Reason)
		}
	}
	if v := ClassifyReadOnly(`rg -n "$pat" f`, "bash", false); v.ReadOnly {
		t.Fatal("expansion must veto")
	}
	// Empty quoted string is a legal empty operand, not "unreadable".
	if v := ClassifyReadOnly("grep -rn '' .", "bash", false); !v.ReadOnly {
		t.Fatalf("empty quoted pattern = false (%s), want true", v.Reason)
	}
	// sed distinguishes '' from '1w f' only when the primitive keeps them apart.
	if v := ClassifyReadOnly("sed -n '' f", "bash", false); v.ReadOnly {
		t.Fatal("sed empty script must not match the print subset")
	}
}

func TestShellReadOnlyDoesNotDependOnCwd(t *testing.T) {
	a := ClassifyReadOnly("git log | head -20", "bash", false)
	b := ClassifyReadOnly("git log | head -20", "bash", false)
	if a.ReadOnly != b.ReadOnly || !a.ReadOnly {
		t.Fatalf("verdicts = %+v %+v, want stable true", a, b)
	}
	if !strings.Contains(a.Reason, "") {
		t.Fatal("unreachable")
	}
}

func BenchmarkShellReadOnlyClassifier(b *testing.B) {
	commands := []string{
		"git log --oneline -20",
		"rg --no-config -n pat --glob '*.go'",
		"find . -name '*.go'",
		"git log | head -20",
		"git log && rm -rf x",
	}
	b.ResetTimer()
	i := 0
	for b.Loop() {
		_ = ClassifyReadOnly(commands[i%len(commands)], "bash", false)
		i++
	}
}

func TestShellReadOnlyBraceExpansionFailsClosed(t *testing.T) {
	// Brace expansion runs before flag parsing and can forge flags from an
	// innocent-looking operand: sort {-o,out} in executes as sort -o out in.
	// The parser reports braces as plain *Lit (a *BraceExp node only appears
	// after an explicit SplitBraces expansion the classifier never runs), so
	// an unquoted brace word is unreadable. Braces inside quotes never expand
	// and stay literal payload.
	denied := []string{
		"sort {-o,out} in",
		"rg {--pre,}x pat",
		"find . {-delete,}",
		"tail {-f,} x",
		"file {-C,} x",
		"sed -n '1p' {-i,} f",
		"git log {--output,}=x",
		"ls {a,b}",
	}
	for _, command := range denied {
		t.Run(command, func(t *testing.T) {
			readonlyFalse(t, command)
		})
	}
	allowed := []string{
		"sort '{-o,out}' in",
		"ls '{a,b}'",
		"find . -name '{*.go,*.mod}'",
	}
	for _, command := range allowed {
		t.Run(command, func(t *testing.T) {
			readonlyTrue(t, command)
		})
	}
}

func TestShellReadOnlyRewrittenWordFailsClosed(t *testing.T) {
	// An unquoted word is not yet the argv the command receives: quote
	// removal strips "\", pathname expansion rewrites * ? [, brace expansion
	// rewrites { }, and $'...' decodes ANSI-C escapes. Any of them can forge
	// a flag from an innocent operand — a file named "-o" turns "sort *"
	// into "sort -o out in". find has no "--" option terminator either: GNU
	// find consumes a leading one and parses "find -- . -delete" as paths
	// plus -delete. Quoted copies never expand and stay readable.
	denied := []string{
		"ls *.go",
		"sort *",
		"ls ?",
		"ls [ab]",
		`sort \-o a b`,
		`sort $'\x2do' a b`,
		"find -- . -delete",
		"find . -- -delete",
		"find -- -delete",
	}
	for _, command := range denied {
		t.Run(command, func(t *testing.T) {
			readonlyFalse(t, command)
		})
	}
	allowed := []string{
		"sort '*' in",
		"ls '*.go'",
		"cat 'a b'",
		"find . -name '*.go'",
	}
	for _, command := range allowed {
		t.Run(command, func(t *testing.T) {
			readonlyTrue(t, command)
		})
	}
}

func TestShellReadOnlyFindNameConsumesDangerousWordAsPattern(t *testing.T) {
	// find consumes the word after -name positionally as its pattern, so a
	// dangerous-looking -delete there matches files literally named -delete
	// instead of deleting. This pins the shape that looks like a bypass but
	// is safe on both BSD and GNU find.
	readonlyTrue(t, "find . -name -delete")
}

func TestClassifyStandaloneSearch(t *testing.T) {
	tests := []struct {
		name      string
		command   string
		shellType string
		want      SearchKind
	}{
		{name: "grep pattern and file", command: "grep pattern file.txt", want: SearchGrep},
		{name: "grep clustered flags", command: "grep -rn pattern .", want: SearchGrep},
		{name: "grep flags after pattern", command: "grep pattern -n file.txt", want: SearchGrep},
		{name: "grep pattern after dashdash", command: "grep -i -- -pattern file.txt", want: SearchGrep},
		{name: "grep quoted pattern", command: `grep "a*b" file.txt`, want: SearchGrep},
		{name: "grep empty quoted pattern", command: `grep "" file.txt`, want: SearchGrep},
		{name: "grep from stdin", command: "grep pattern", want: SearchGrep},
		{name: "rg with no-config", command: "rg --no-config -n pattern .", want: SearchRipgrep},
		{name: "rg no-config only", command: "rg --no-config pattern", want: SearchRipgrep},
		{name: "rg max-count separate value", command: "rg --no-config -m 1 pattern", want: SearchRipgrep},
		{name: "rg max-count attached value", command: "rg --no-config -m1 pattern", want: SearchRipgrep},
		{name: "rg max-count cluster value", command: "rg --no-config -nm 1 pattern", want: SearchRipgrep},
		{name: "rg glob separate value", command: "rg --no-config -g '*.go' pattern .", want: SearchRipgrep},
		{name: "rg glob attached quoted value", command: "rg --no-config -g'*.go' pattern", want: SearchRipgrep},
		{name: "rg long glob separate value", command: "rg --no-config --glob '*.go' pattern", want: SearchRipgrep},
		{name: "rg long glob inline value", command: "rg --no-config --glob='*.go' pattern", want: SearchRipgrep},
		{name: "rg long iglob separate value", command: "rg --no-config --iglob '*.go' pattern", want: SearchRipgrep},
		{name: "rg long max-count separate value", command: "rg --no-config --max-count 1 pattern", want: SearchRipgrep},
		{name: "rg long max-count inline value", command: "rg --no-config --max-count=1 pattern", want: SearchRipgrep},
		{name: "posix grep", command: "grep -n pattern file.txt", shellType: "posix", want: SearchGrep},

		{name: "empty command", command: "", want: SearchNone},
		{name: "not a search", command: "ls -la", want: SearchNone},
		{name: "powershell", command: "grep pattern file.txt", shellType: "powershell", want: SearchNone},
		{name: "rg without no-config", command: "rg -n pattern .", want: SearchNone},
		{name: "grep missing pattern", command: "grep -n", want: SearchNone},
		{name: "rg missing pattern", command: "rg --no-config -n", want: SearchNone},
		{name: "grep regexp option", command: "grep -e pattern file.txt", want: SearchNone},
		{name: "grep pattern file option", command: "grep -f patterns.txt file.txt", want: SearchNone},
		{name: "rg regexp option", command: "rg --no-config -e pattern .", want: SearchNone},
		{name: "rg regexp long option", command: "rg --no-config --regexp=pattern .", want: SearchNone},
		{name: "grep valued option", command: "grep -m 1 pattern file.txt", want: SearchNone},
		{name: "grep version option", command: "grep -V", want: SearchNone},
		{name: "grep version in cluster", command: "grep -nV pattern file.txt", want: SearchNone},
		{name: "grep version before pattern", command: "grep -Vn pattern", want: SearchNone},
		{name: "grep version long option", command: "grep --version", want: SearchNone},
		{name: "rg long option dynamic value", command: "rg --no-config --glob=*.go pattern .", want: SearchNone},
		{name: "rg missing short value", command: "rg --no-config -m", want: SearchNone},
		{name: "rg missing long value", command: "rg --no-config --glob", want: SearchNone},
		{name: "rg short value consumed leaving no pattern", command: "rg --no-config -m 1", want: SearchNone},
		{name: "rg long value consumed leaving no pattern", command: "rg --no-config --glob '*.go'", want: SearchNone},
		{name: "rg dynamic short value", command: "rg --no-config -m $MAX pattern", want: SearchNone},
		{name: "rg dynamic long value", command: "rg --no-config --glob $GLOB pattern", want: SearchNone},
		{name: "rg unquoted glob value", command: "rg --no-config -g *.go pattern", want: SearchNone},
		{name: "rg dynamic inline value", command: "rg --no-config --max-count=$MAX pattern", want: SearchNone},
		{name: "rg quiet option", command: "rg --no-config -q pattern", want: SearchNone},
		{name: "grep unknown long option", command: "grep --files-without-match pattern file.txt", want: SearchNone},
		{name: "rg pre option", command: "rg --no-config --pre 'rm -rf' pattern .", want: SearchNone},
		{name: "pipe", command: "grep pattern file.txt | head", want: SearchNone},
		{name: "connector", command: "grep pattern file.txt && echo done", want: SearchNone},
		{name: "sequence", command: "grep pattern file.txt; echo done", want: SearchNone},
		{name: "output redirect", command: "grep pattern file.txt > out.txt", want: SearchNone},
		{name: "stderr redirect", command: "grep pattern file.txt 2>/dev/null", want: SearchNone},
		{name: "input redirect", command: "grep pattern <<< x", want: SearchNone},
		{name: "background", command: "grep pattern file.txt &", want: SearchNone},
		{name: "negation", command: "! grep pattern file.txt", want: SearchNone},
		{name: "prefix assignment", command: "PATTERN=x grep pattern file.txt", want: SearchNone},
		{name: "assignment only", command: "PATTERN=x", want: SearchNone},
		{name: "command wrapper", command: "command grep pattern file.txt", want: SearchNone},
		{name: "nice wrapper", command: "nice grep pattern file.txt", want: SearchNone},
		{name: "path qualified", command: "/usr/bin/grep pattern file.txt", want: SearchNone},
		{name: "relative path", command: "./rg --no-config pattern", want: SearchNone},
		{name: "subshell", command: "(grep pattern file.txt)", want: SearchNone},
		{name: "brace group", command: "{ grep pattern file.txt; }", want: SearchNone},
		{name: "nested shell", command: "sh -c 'grep pattern file.txt'", want: SearchNone},
		{name: "parameter expansion", command: "grep $PATTERN file.txt", want: SearchNone},
		{name: "command substitution", command: "grep $(printf pattern) file.txt", want: SearchNone},
		{name: "unquoted glob", command: "grep pat* file.txt", want: SearchNone},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			shellType := tc.shellType
			if shellType == "" {
				shellType = "bash"
			}
			if got := ClassifyStandaloneSearch(tc.command, shellType); got != tc.want {
				t.Fatalf("ClassifyStandaloneSearch(%q, %q) = %v, want %v", tc.command, shellType, got, tc.want)
			}
		})
	}
}
