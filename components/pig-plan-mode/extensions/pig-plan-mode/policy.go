package pigplanmode

import (
	"regexp"
	"strings"
)

// Read-only Bash policy ported from @narumitw/pi-plan-mode 0.70.0
// (src/tool-policy.ts). Plan mode allows only reviewed inspection commands and
// rejects shell mutation, expansion, redirection, and destructive flags.

var (
	blockedBashCommands = map[string]bool{
		"rm": true, "rmdir": true, "mv": true, "cp": true, "mkdir": true,
		"touch": true, "chmod": true, "chown": true, "chgrp": true, "ln": true,
		"tee": true, "truncate": true, "dd": true, "sudo": true, "su": true,
		"kill": true, "pkill": true, "killall": true, "reboot": true,
		"shutdown": true, "vim": true, "vi": true, "nano": true, "emacs": true,
		"code": true, "subl": true,
	}
	readOnlyBashCommands = map[string]bool{
		"cat": true, "head": true, "tail": true, "grep": true, "find": true,
		"ls": true, "pwd": true, "echo": true, "printf": true, "wc": true,
		"sort": true, "uniq": true, "diff": true, "file": true, "stat": true,
		"du": true, "df": true, "tree": true, "which": true, "whereis": true,
		"type": true, "printenv": true, "uname": true, "whoami": true, "id": true,
		"date": true, "uptime": true, "ps": true, "jq": true, "rg": true,
		"fd": true, "bat": true, "eza": true, "true": true, "readlink": true,
		"cut": true, "nl": true, "fgrep": true, "free": true, "nproc": true,
		"md5sum": true, "objdump": true, "findmnt": true,
	}
	safeShortIBashCommands = map[string]bool{
		"rg": true, "grep": true, "fgrep": true, "git": true, "diff": true,
		"fd": true, "ls": true, "sort": true, "find": true, "bat": true,
		"eza": true, "nl": true, "objdump": true, "findmnt": true,
	}
	safeGitSubcommands = map[string]bool{
		"status": true, "log": true, "diff": true, "show": true,
		"branch": true, "remote": true, "ls-files": true, "grep": true,
	}
	safeGhPaths = map[string]bool{
		"pr view": true, "pr list": true, "issue view": true, "issue list": true,
	}
	shellAssignmentPattern = regexp.MustCompile(`(?:^|\s)[A-Za-z_][A-Za-z0-9_]*=`)
	sedPrintScriptPattern  = regexp.MustCompile(`^\d+(,\d+)?p$`)
	testRegularFilePattern = regexp.MustCompile(`^test[ \t]+-f[ \t]+(?:[\w./-]+|'[^']+'|"[^"\\]+")$`)
	gitShortDangerPattern  = regexp.MustCompile(`^-[^-]*[dDmMcCu]`)
	gitBranchLongDanger    = [][2]string{
		{"--delete", "--del"},
		{"--move", "--mov"},
		{"--copy", "--cop"},
		{"--edit-description", "--e"},
		{"--unset-upstream", "--u"},
		{"--set-upstream-to", "--set-u"},
		{"--create-reflog", "--creat"},
	}
)

// IsSafeBashCommand reports whether command is a reviewed read-only Bash
// command allowed while Plan mode is active.
func IsSafeBashCommand(command string) bool {
	_, blocked := FindBlockedBashSegment(command)
	return !blocked
}

// FindBlockedBashSegment returns the first command segment that the Plan-mode
// read-only policy rejects. Unsupported shell syntax blocks the whole command.
func FindBlockedBashSegment(command string) (string, bool) {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return "(empty command)", true
	}
	segments, ok := splitShellSegments(trimmed)
	if !ok {
		return trimmed, true
	}
	for _, segment := range segments {
		if !isSafeBashSegment(segment) {
			return segment, true
		}
	}
	return "", false
}

func splitShellSegments(command string) ([]string, bool) {
	var segments []string
	var quote byte
	escaped := false
	start := 0
	for i := 0; i < len(command); i++ {
		ch := command[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		if ch == '>' || ch == '<' || ch == '(' || ch == ')' {
			return nil, false
		}
		var next byte
		if i+1 < len(command) {
			next = command[i+1]
		}
		if ch == '&' && next != '&' {
			return nil, false
		}
		sepLen := 0
		switch {
		case ch == ';' || ch == '|':
			if next == ch {
				sepLen = 2
			} else {
				sepLen = 1
			}
		case ch == '&' && next == '&':
			sepLen = 2
		}
		if sepLen == 0 {
			continue
		}
		segment := strings.TrimSpace(command[start:i])
		if segment == "" {
			return nil, false
		}
		segments = append(segments, segment)
		i += sepLen - 1
		start = i + 1
	}
	if quote != 0 || escaped {
		return nil, false
	}
	last := strings.TrimSpace(command[start:])
	if last == "" {
		return nil, false
	}
	return append(segments, last), true
}

func hasShellExpansion(segment string) bool {
	var quote byte
	escaped := false
	for i := 0; i < len(segment); i++ {
		ch := segment[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else if ch == '$' && quote == '"' {
				return true
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		switch ch {
		case '$', '*', '?', '[', '{':
			return true
		}
	}
	return false
}

func shellWords(segment string) ([]string, bool) {
	var words []string
	var word strings.Builder
	var quote byte
	escaped := false
	for i := 0; i < len(segment); i++ {
		ch := segment[i]
		if escaped {
			word.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else {
				word.WriteByte(ch)
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
		} else if ch == ' ' || ch == '\t' {
			if word.Len() > 0 {
				words = append(words, word.String())
				word.Reset()
			}
		} else {
			word.WriteByte(ch)
		}
	}
	if quote != 0 || escaped {
		return nil, false
	}
	if word.Len() > 0 {
		words = append(words, word.String())
	}
	return words, true
}

func hasSafeBashArguments(command string, args []string) bool {
	forbidden := map[string]bool{
		"--in-place": true, "--fix": true, "--write": true,
		"-delete": true, "--delete": true,
	}
	if !safeShortIBashCommands[command] {
		forbidden["-i"] = true
	}
	for _, arg := range args {
		if forbidden[arg] {
			return false
		}
	}
	if command == "sed" {
		for _, arg := range args {
			if strings.HasPrefix(arg, "--in-place=") {
				return false
			}
			if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg[1:], "i") {
				return false
			}
		}
	}
	if command == "find" {
		for _, arg := range args {
			switch arg {
			case "-exec", "-execdir", "-ok", "-okdir", "-fprint", "-fprint0", "-fprintf", "-fls":
				return false
			}
		}
	}
	if command == "date" {
		for _, arg := range args {
			if arg == "-s" || strings.HasPrefix(arg, "--set") {
				return false
			}
		}
	}
	if command == "sort" || command == "tree" {
		for _, arg := range args {
			if arg == "-o" || (strings.HasPrefix(arg, "-o") && !strings.HasPrefix(arg, "--")) || strings.HasPrefix(arg, "--output") {
				return false
			}
		}
	}
	if command == "sort" {
		for _, arg := range args {
			if arg == "-T" || (strings.HasPrefix(arg, "-T") && len(arg) > 2) ||
				strings.HasPrefix(arg, "--temporary-directory") || strings.HasPrefix(arg, "--compress-program") {
				return false
			}
		}
	}
	if command == "diff" {
		for _, arg := range args {
			if arg == "--output" || strings.HasPrefix(arg, "--output=") {
				return false
			}
		}
	}
	if command == "uniq" {
		nonFlags := 0
		for _, arg := range args {
			if !strings.HasPrefix(arg, "-") {
				nonFlags++
			}
		}
		if nonFlags > 1 {
			return false
		}
	}
	if command == "fd" {
		for _, arg := range args {
			for _, flag := range []string{"-x", "-X", "--exec", "--exec-batch"} {
				if arg == flag || strings.HasPrefix(arg, flag+"=") {
					return false
				}
			}
		}
	}
	if command == "rg" {
		for _, arg := range args {
			if arg == "--pre" || strings.HasPrefix(arg, "--pre=") {
				return false
			}
		}
	}
	if command == "bat" {
		for _, arg := range args {
			if arg == "--pager" || strings.HasPrefix(arg, "--pager=") {
				return false
			}
		}
	}
	return true
}

func isSafeBashSegment(segment string) bool {
	if hasShellExpansion(segment) || shellAssignmentPattern.MatchString(segment) {
		return false
	}
	tokens, ok := shellWords(segment)
	if !ok || len(tokens) == 0 {
		return false
	}
	command := strings.ToLower(tokens[0])
	if command == "" || blockedBashCommands[command] {
		return false
	}
	args := tokens[1:]
	if !hasSafeBashArguments(command, args) {
		return false
	}
	switch command {
	case "test":
		return testRegularFilePattern.MatchString(segment)
	case "hostname":
		return len(args) == 0
	}
	if readOnlyBashCommands[command] {
		return true
	}
	return isSafeStructuredBashCommand(command, args)
}

func isSafeStructuredBashCommand(command string, args []string) bool {
	switch command {
	case "git":
		return isSafeGitCommand(args)
	case "gh":
		return isSafeGhCommand(args)
	case "sed":
		return isSafeSedCommand(args)
	case "node", "python", "python3", "tsc", "biome", "ruff", "ty":
		return isSafeToolVersionCommand(command, args)
	case "npm":
		return isSafeNpmCommand(args)
	case "cargo", "go", "pytest", "vitest", "jest":
		sub := firstBashSubcommand(args)
		return sub == "test" || sub == "check" || command == "pytest" || command == "vitest" || command == "jest"
	}
	return false
}

func firstBashSubcommand(args []string) string {
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			return strings.ToLower(arg)
		}
	}
	return ""
}

func isSafeSedCommand(args []string) bool {
	script := firstBashSubcommand(args)
	if script == "" || !sedPrintScriptPattern.MatchString(script) {
		return false
	}
	for _, arg := range args {
		if arg == "-n" {
			return true
		}
		if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg[1:], "n") {
			return true
		}
	}
	return false
}

func isSafeToolVersionCommand(command string, args []string) bool {
	for _, arg := range args {
		if arg == "--version" {
			return true
		}
	}
	if command != "tsc" {
		return false
	}
	hasNoEmit := false
	for _, arg := range args {
		if arg == "--noEmit" {
			hasNoEmit = true
		}
	}
	return hasNoEmit && !hasFlagPrefix(args, "--incremental", "--tsBuildInfoFile", "--generateTrace")
}

func hasFlagPrefix(args []string, flags ...string) bool {
	for _, arg := range args {
		for _, flag := range flags {
			if arg == flag || strings.HasPrefix(arg, flag+"=") {
				return true
			}
		}
	}
	return false
}

func isSafeNpmCommand(args []string) bool {
	idx := -1
	for i, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			idx = i
			break
		}
	}
	sub := ""
	if idx >= 0 {
		sub = strings.ToLower(args[idx])
	}
	if sub == "audit" {
		for _, arg := range args[idx+1:] {
			if arg == "fix" {
				return false
			}
		}
	}
	switch sub {
	case "list", "ls", "view", "info", "search", "outdated", "audit", "test":
		return true
	case "run":
		if len(args) > 1 {
			switch args[1] {
			case "test", "check", "typecheck", "lint":
				return true
			}
		}
	}
	return false
}

func isSafeGitCommand(args []string) bool {
	index := 0
	for index < len(args) {
		arg := args[index]
		if arg == "--no-pager" || arg == "--no-optional-locks" {
			index++
			continue
		}
		if arg != "-C" {
			break
		}
		// Switching repositories can introduce executable configuration and
		// hooks, so -C is never allowed without a verified working directory.
		return false
	}
	if index >= len(args) {
		return false
	}
	subcommand := strings.ToLower(args[index])
	if subcommand == "" || strings.HasPrefix(subcommand, "-") {
		return false
	}
	subArgs := args[index+1:]
	if !safeGitSubcommands[subcommand] || !hasSafeGitArguments(subcommand, subArgs) {
		return false
	}
	switch subcommand {
	case "branch":
		return isSafeGitBranchArguments(subArgs)
	case "remote":
		return isSafeGitRemoteArguments(subArgs)
	case "grep":
		return isSafeGitGrepArguments(subArgs)
	}
	return true
}

func hasSafeGitArguments(subcommand string, args []string) bool {
	for _, arg := range args {
		if arg == "--help" || arg == "--show-signature" || strings.HasPrefix(arg, "--show-signature=") ||
			strings.Contains(arg, "%G") || arg == "--output" || strings.HasPrefix(arg, "--output=") ||
			arg == "--ext-diff" || strings.HasPrefix(arg, "--ext-diff=") ||
			arg == "--textconv" || strings.HasPrefix(arg, "--textconv=") ||
			arg == "--paginate" || arg == "--open-files-in-pager" || strings.HasPrefix(arg, "--open-files-in-pager=") {
			return false
		}
		if subcommand == "grep" && (arg == "-O" || strings.HasPrefix(arg, "-O")) {
			return false
		}
	}
	return true
}

func matchesLongOptionPrefix(argument, option, shortest string) bool {
	optionName := argument
	if idx := strings.IndexByte(argument, '='); idx >= 0 {
		optionName = argument[:idx]
	}
	return len(optionName) >= len(shortest) && strings.HasPrefix(option, optionName)
}

func isSafeGitBranchArguments(args []string) bool {
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			return false
		}
		if gitShortDangerPattern.MatchString(arg) {
			return false
		}
		for _, pair := range gitBranchLongDanger {
			if matchesLongOptionPrefix(arg, pair[0], pair[1]) {
				return false
			}
		}
	}
	return true
}

func isSafeGitRemoteArguments(args []string) bool {
	actionIndex := -1
	for i, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			actionIndex = i
			break
		}
	}
	if actionIndex < 0 {
		return true
	}
	action := args[actionIndex]
	if action == "get-url" {
		return true
	}
	if action != "show" {
		return false
	}
	showArgs := args[actionIndex+1:]
	hasN := false
	remotes := 0
	for _, arg := range showArgs {
		if arg == "--" {
			return false
		}
		if arg == "-n" {
			hasN = true
		}
		if !strings.HasPrefix(arg, "-") {
			remotes++
		}
	}
	return remotes == 0 || (remotes == 1 && hasN)
}

func isSafeGitGrepArguments(args []string) bool {
	for _, arg := range args {
		if matchesLongOptionPrefix(arg, "--textconv", "--textc") ||
			matchesLongOptionPrefix(arg, "--open-files-in-pager", "--op") ||
			matchesLongOptionPrefix(arg, "--ext-grep", "--ext") {
			return false
		}
	}
	return true
}

func isSafeGhCommand(args []string) bool {
	if len(args) < 2 {
		return false
	}
	group := strings.ToLower(args[0])
	action := strings.ToLower(args[1])
	if group == "" || action == "" || strings.HasPrefix(group, "-") || strings.HasPrefix(action, "-") {
		return false
	}
	if !safeGhPaths[group+" "+action] {
		return false
	}
	return isSafeGhReadArguments(args[2:])
}

func isSafeGhReadArguments(args []string) bool {
	hasJSON := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-w") || arg == "--web" || strings.HasPrefix(arg, "--web=") ||
			arg == "--browser" || strings.HasPrefix(arg, "--browser=") ||
			arg == "--paginate" || arg == "--pager" || strings.HasPrefix(arg, "--pager=") ||
			arg == "--output" || strings.HasPrefix(arg, "--output=") {
			return false
		}
		if arg == "--json" {
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return false
			}
			hasJSON = true
			i++
		} else if strings.HasPrefix(arg, "--json=") {
			if arg == "--json=" {
				return false
			}
			hasJSON = true
		}
	}
	return hasJSON
}
