package migration

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
)

// LoadProblem is one problem found while loading migration files.
//
//nolint:govet // fieldalignment: public declaration order mirrors the ADR.
type LoadProblem struct {
	File    string
	Line    int
	Version int64
	Message string
}

// LoadError collects every problem found in one Load call.
type LoadError struct {
	Problems []LoadProblem
}

// Error renders every problem, separated by semicolons.
func (e *LoadError) Error() string {
	if e == nil || len(e.Problems) == 0 {
		return "migration: load failed"
	}
	parts := make([]string, 0, len(e.Problems))
	for _, problem := range e.Problems {
		location := problem.File
		if location == "" {
			location = "migrations"
		}
		if problem.Line > 0 {
			location = fmt.Sprintf("%s:%d", location, problem.Line)
		}
		parts = append(parts, location+": "+problem.Message)
	}
	return "migration: load failed: " + strings.Join(parts, "; ")
}

//nolint:govet // fieldalignment: fields grouped for readability.
type loadedFile struct {
	version   int64
	name      string
	direction Direction
	script    Script
	checksum  string
}

type directiveFlags struct {
	destructive    bool
	noTransaction  bool
	foreignKeysOff bool
}

//nolint:govet // fieldalignment: fields grouped for readability.
type nameKey struct {
	version   int64
	direction Direction
}

// Load reads the migration files in dir from files. Non-.sql files are
// ignored. Every problem is returned together in a *LoadError.
func Load(files fs.FS, dir string) (*Set, error) {
	if files == nil {
		return nil, errors.New("migration: nil filesystem")
	}
	entries, err := fs.ReadDir(files, dir)
	if err != nil {
		return nil, fmt.Errorf("migration: read migration directory %q: %w", dir, err)
	}
	var problems []LoadProblem
	var loaded []loadedFile
	byKey := make(map[nameKey][]loadedFile)
	namesByVersion := make(map[int64]map[string]struct{})
	upVersions := make(map[int64]struct{})
	downVersions := make(map[int64]struct{})

	for _, entry := range entries {
		fileName := entry.Name()
		if !strings.HasSuffix(fileName, ".sql") {
			continue
		}
		filePath := path.Join(dir, fileName)
		if entry.IsDir() {
			problems = append(problems, LoadProblem{
				File:    filePath,
				Message: "invalid migration file name: not a regular file",
			})
			continue
		}
		version, migrationName, direction, ok := parseMigrationFileName(fileName)
		if !ok {
			problems = append(problems, LoadProblem{
				File:    filePath,
				Message: "invalid migration file name",
			})
			continue
		}
		data, readErr := fs.ReadFile(files, filePath)
		if readErr != nil {
			problems = append(problems, LoadProblem{
				File:    filePath,
				Version: version,
				Message: "read failed: " + readErr.Error(),
			})
			continue
		}
		content := strings.TrimPrefix(string(data), "\ufeff")
		scanned := scanScript(content)
		for _, problem := range scanned.problems {
			problems = append(problems, LoadProblem{
				File:    filePath,
				Line:    problem.line,
				Version: version,
				Message: problem.message,
			})
		}
		flags, directiveProblems := parseDirectives(scanned.comments)
		for _, problem := range directiveProblems {
			problems = append(problems, LoadProblem{
				File:    filePath,
				Line:    problem.line,
				Version: version,
				Message: problem.message,
			})
		}
		statementCount, hasCode := scanned.statements, scanned.hasCode
		if !hasCode {
			problems = append(problems, LoadProblem{
				File:    filePath,
				Version: version,
				Message: "empty script",
			})
		}
		if flags.noTransaction && hasCode && statementCount != 1 {
			problems = append(problems, LoadProblem{
				File:    filePath,
				Version: version,
				Message: "no-transaction script must contain exactly one statement",
			})
		}
		if flags.noTransaction && hasCode {
			if transaction, ok := transactionControlStatement(scanned.leadingWords); ok {
				problems = append(problems, LoadProblem{
					File:    filePath,
					Version: version,
					Message: "no-transaction script must not contain transaction control statement " + transaction,
				})
			}
		}
		if flags.foreignKeysOff && flags.noTransaction {
			problems = append(problems, LoadProblem{
				File:    filePath,
				Version: version,
				Message: "foreign-keys-off cannot be combined with no-transaction",
			})
		}
		reasons := scriptReasons(content, flags.destructive)
		script := Script{
			File:           filePath,
			SQL:            content,
			Destructive:    len(reasons) > 0,
			NoTransaction:  flags.noTransaction,
			ForeignKeysOff: flags.foreignKeysOff,
			reasons:        reasons,
		}
		item := loadedFile{
			version:   version,
			name:      migrationName,
			direction: direction,
			script:    script,
		}
		if direction == DirectionUp {
			normalized := strings.ReplaceAll(content, "\r\n", "\n")
			sum := sha256.Sum256([]byte(normalized))
			item.checksum = hex.EncodeToString(sum[:])
			upVersions[version] = struct{}{}
		} else {
			downVersions[version] = struct{}{}
		}
		loaded = append(loaded, item)
		key := nameKey{version: version, direction: direction}
		byKey[key] = append(byKey[key], item)
		if namesByVersion[version] == nil {
			namesByVersion[version] = make(map[string]struct{})
		}
		namesByVersion[version][migrationName] = struct{}{}
	}

	for key, items := range byKey {
		if len(items) <= 1 {
			continue
		}
		for _, item := range items[1:] {
			problems = append(problems, LoadProblem{
				File:    item.script.File,
				Version: key.version,
				Message: fmt.Sprintf("duplicate %s file for version %d", key.direction, key.version),
			})
		}
	}
	for version, names := range namesByVersion {
		if len(names) <= 1 {
			continue
		}
		nameList := make([]string, 0, len(names))
		for name := range names {
			nameList = append(nameList, name)
		}
		slices.Sort(nameList)
		for _, item := range loaded {
			if item.version == version && len(problemsConsidered(problems, item.script.File, "different names for version")) == 0 {
				problems = append(problems, LoadProblem{
					File:    item.script.File,
					Version: version,
					Message: fmt.Sprintf("different names for version %d: %s", version, strings.Join(nameList, ", ")),
				})
				break
			}
		}
	}
	for version := range downVersions {
		if _, ok := upVersions[version]; ok {
			continue
		}
		for _, item := range loaded {
			if item.version == version && item.direction == DirectionDown {
				problems = append(problems, LoadProblem{
					File:    item.script.File,
					Version: version,
					Message: fmt.Sprintf("down without up for version %d", version),
				})
				break
			}
		}
	}

	if len(problems) > 0 {
		slices.SortFunc(problems, func(left, right LoadProblem) int {
			if left.Version != right.Version {
				if left.Version < right.Version {
					return -1
				}
				return 1
			}
			if c := strings.Compare(left.File, right.File); c != 0 {
				return c
			}
			if left.Line != right.Line {
				if left.Line < right.Line {
					return -1
				}
				return 1
			}
			return strings.Compare(left.Message, right.Message)
		})
		return nil, &LoadError{Problems: problems}
	}

	versions := make([]int64, 0, len(upVersions))
	for version := range upVersions {
		versions = append(versions, version)
	}
	slices.Sort(versions)
	migrations := make([]Migration, 0, len(versions))
	for _, version := range versions {
		upItems := byKey[nameKey{version: version, direction: DirectionUp}]
		downItems := byKey[nameKey{version: version, direction: DirectionDown}]
		up := upItems[0]
		item := Migration{
			Version:  version,
			Name:     up.name,
			Up:       up.script,
			Checksum: up.checksum,
		}
		if len(downItems) == 1 {
			down := downItems[0].script
			item.Down = &down
		}
		migrations = append(migrations, item)
	}
	return &Set{dir: dir, migrations: migrations}, nil
}

func problemsConsidered(problems []LoadProblem, file, prefix string) []LoadProblem {
	var out []LoadProblem
	for _, problem := range problems {
		if problem.File == file && strings.HasPrefix(problem.Message, prefix) {
			out = append(out, problem)
		}
	}
	return out
}

func parseMigrationFileName(fileName string) (int64, string, Direction, bool) {
	var base string
	var direction Direction
	switch {
	case strings.HasSuffix(fileName, ".up.sql"):
		base = strings.TrimSuffix(fileName, ".up.sql")
		direction = DirectionUp
	case strings.HasSuffix(fileName, ".down.sql"):
		base = strings.TrimSuffix(fileName, ".down.sql")
		direction = DirectionDown
	default:
		return 0, "", "", false
	}
	separator := strings.IndexByte(base, '_')
	if separator <= 0 || separator == len(base)-1 {
		return 0, "", "", false
	}
	versionText := base[:separator]
	migrationName := base[separator+1:]
	if !allDigits(versionText) {
		return 0, "", "", false
	}
	version, err := strconv.ParseInt(versionText, 10, 64)
	if err != nil || version <= 0 {
		return 0, "", "", false
	}
	if !validMigrationName(migrationName) {
		return 0, "", "", false
	}
	return version, migrationName, direction, true
}

func allDigits(text string) bool {
	if text == "" {
		return false
	}
	for index := 0; index < len(text); index++ {
		if text[index] < '0' || text[index] > '9' {
			return false
		}
	}
	return true
}

func validMigrationName(name string) bool {
	if name == "" {
		return false
	}
	for index := 0; index < len(name); index++ {
		c := name[index]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

//nolint:govet // fieldalignment: fields grouped for readability.
type directiveProblem struct {
	line    int
	message string
}

//nolint:govet // fieldalignment: fields grouped for readability.
type lineComment struct {
	line      int
	text      string
	afterCode bool
}

func parseDirectives(comments []lineComment) (directiveFlags, []directiveProblem) {
	var flags directiveFlags
	var problems []directiveProblem
	for _, comment := range comments {
		directive, candidate := directiveCandidate(comment.text)
		if !candidate {
			continue
		}
		if comment.afterCode {
			problems = append(problems, directiveProblem{
				line:    comment.line,
				message: "directive below the first SQL statement",
			})
			continue
		}
		if !strings.HasPrefix(comment.text, "migration:") {
			problems = append(problems, directiveProblem{
				line:    comment.line,
				message: fmt.Sprintf("malformed directive %q; use \"-- migration: <name>\"", comment.text),
			})
			continue
		}
		switch directive {
		case "destructive":
			flags.destructive = true
		case "no-transaction":
			flags.noTransaction = true
		case "foreign-keys-off":
			flags.foreignKeysOff = true
		default:
			problems = append(problems, directiveProblem{
				line:    comment.line,
				message: fmt.Sprintf("unknown directive %q", directive),
			})
		}
	}
	return flags, problems
}

func directiveCandidate(text string) (string, bool) {
	if len(text) < len("migration") || !strings.EqualFold(text[:len("migration")], "migration") {
		return "", false
	}
	rest := text[len("migration"):]
	rest = strings.TrimLeft(rest, " \t")
	if !strings.HasPrefix(rest, ":") {
		return "", false
	}
	if !strings.HasPrefix(text, "migration:") {
		return "", true
	}
	return strings.TrimSpace(strings.TrimPrefix(text, "migration:")), true
}

//nolint:govet // fieldalignment: fields grouped for readability.
type scriptScan struct {
	statements   int
	hasCode      bool
	comments     []lineComment
	leadingWords []string
	problems     []directiveProblem
}

// scanScript is the single lexical scan of a migration script. Directives,
// statement counting and the leading words for transaction-control checks all
// come from its result, so they cannot disagree about comments or quotes. A
// block comment ends at the first */, as SQLite does; a nested /* or an
// unterminated block comment is a problem with its line.
func scanScript(sql string) scriptScan {
	var scan scriptScan
	line := 1
	seenCode := false
	current := false
	leadingOpen := true
	length := len(sql)
	index := 0
	for index < length {
		c := sql[index]
		if c == '\n' {
			line++
			index++
			continue
		}
		if isSpace(c) {
			index++
			continue
		}
		if c == '-' && index+1 < length && sql[index+1] == '-' {
			start := index + 2
			end := start
			for end < length && sql[end] != '\n' {
				end++
			}
			text := strings.TrimSpace(strings.TrimSuffix(sql[start:end], "\r"))
			scan.comments = append(scan.comments, lineComment{line: line, text: text, afterCode: seenCode})
			index = end
			continue
		}
		if c == '/' && index+1 < length && sql[index+1] == '*' {
			startLine := line
			index += 2
			closed := false
			for index < length {
				switch {
				case sql[index] == '\n':
					line++
					index++
				case sql[index] == '/' && index+1 < length && sql[index+1] == '*':
					scan.problems = append(scan.problems, directiveProblem{
						line:    line,
						message: "nested block comment",
					})
					index += 2
				case sql[index] == '*' && index+1 < length && sql[index+1] == '/':
					index += 2
					closed = true
				default:
					index++
				}
				if closed {
					break
				}
			}
			if !closed {
				scan.problems = append(scan.problems, directiveProblem{
					line:    startLine,
					message: "unterminated block comment",
				})
			}
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			seenCode = true
			current = true
			leadingOpen = false
			quote := c
			index++
			for index < length {
				if sql[index] == '\n' {
					line++
					index++
					continue
				}
				if sql[index] == quote {
					if index+1 < length && sql[index+1] == quote {
						index += 2
						continue
					}
					index++
					break
				}
				index++
			}
			continue
		}
		if c == '[' {
			seenCode = true
			current = true
			leadingOpen = false
			index++
			for index < length && sql[index] != ']' {
				if sql[index] == '\n' {
					line++
				}
				index++
			}
			if index < length {
				index++
			}
			continue
		}
		if c == '$' {
			if tag, ok := dollarQuoteTag(sql[index:]); ok {
				seenCode = true
				current = true
				leadingOpen = false
				start := index + len(tag)
				closing := strings.Index(sql[start:], tag)
				if closing < 0 {
					line += strings.Count(sql[index:], "\n")
					index = length
				} else {
					end := start + closing + len(tag)
					line += strings.Count(sql[index:end], "\n")
					index = end
				}
				continue
			}
		}
		if c == ';' {
			if current {
				scan.statements++
				current = false
				leadingOpen = false
			}
			index++
			continue
		}
		if leadingOpen && ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) && len(scan.leadingWords) < 2 {
			start := index
			for index < length && isWordByte(sql[index]) {
				index++
			}
			scan.leadingWords = append(scan.leadingWords, strings.ToUpper(sql[start:index]))
			if len(scan.leadingWords) >= 2 {
				leadingOpen = false
			}
			seenCode = true
			current = true
			continue
		}
		if leadingOpen {
			leadingOpen = false
		}
		seenCode = true
		current = true
		index++
	}
	if current {
		scan.statements++
	}
	scan.hasCode = seenCode
	return scan
}

func transactionControlStatement(words []string) (string, bool) {
	if len(words) == 0 {
		return "", false
	}
	switch words[0] {
	case "BEGIN", "COMMIT", "END", "ROLLBACK", "ABORT", "SAVEPOINT", "RELEASE":
		return words[0], true
	case "START":
		if len(words) > 1 && words[1] == "TRANSACTION" {
			return "START TRANSACTION", true
		}
	case "PREPARE":
		if len(words) > 1 && words[1] == "TRANSACTION" {
			return "PREPARE TRANSACTION", true
		}
	}
	return "", false
}

func scriptReasons(sql string, directiveDestructive bool) []string {
	var reasons []string
	if directiveDestructive {
		reasons = append(reasons, "migration: destructive directive")
	}
	for _, keyword := range []string{"DROP", "TRUNCATE", "DELETE"} {
		if containsWholeWord(sql, keyword) {
			reasons = append(reasons, "contains "+keyword)
		}
	}
	return reasons
}

func containsWholeWord(sql, word string) bool {
	upper := strings.ToUpper(sql)
	needle := strings.ToUpper(word)
	start := 0
	for start < len(upper) {
		offset := strings.Index(upper[start:], needle)
		if offset < 0 {
			return false
		}
		pos := start + offset
		beforeOK := pos == 0 || !isWordByte(upper[pos-1])
		after := pos + len(needle)
		afterOK := after >= len(upper) || !isWordByte(upper[after])
		if beforeOK && afterOK {
			return true
		}
		start = pos + 1
	}
	return false
}

func isWordByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func dollarQuoteTag(rest string) (string, bool) {
	if len(rest) < 2 || rest[0] != '$' {
		return "", false
	}
	index := 1
	for index < len(rest) {
		c := rest[index]
		if c == '$' {
			return rest[:index+1], true
		}
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' {
			return "", false
		}
		index++
	}
	return "", false
}
