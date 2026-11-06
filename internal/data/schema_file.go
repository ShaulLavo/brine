package data

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// SchemaArtifact is the non-executable evidence sent with a release declaration.
type SchemaArtifact struct {
	Definition SQLiteSchemaDefinition `json:"definition"`
	Digest     string                 `json:"digest"`
}

func (a SchemaInitializer) Artifact() (SchemaArtifact, []byte, error) {
	raw, err := json.Marshal(a)
	if err != nil {
		return SchemaArtifact{}, nil, err
	}
	sum := sha256.Sum256(raw)
	return SchemaArtifact{Definition: a.Definition, Digest: "sha256:" + hex.EncodeToString(sum[:])}, raw, nil
}

var schemaNumber = regexp.MustCompile(`^(?:0[xX][0-9a-fA-F](?:_?[0-9a-fA-F])*|(?:[0-9](?:_?[0-9])*(?:\.[0-9]*(?:_?[0-9])*)?|\.[0-9](?:_?[0-9])*)(?:[eE][+-]?[0-9](?:_?[0-9])*)?)`)

type schemaToken struct {
	text  string
	line  int
	start int
}
type schemaEntry struct {
	tokens    []schemaToken
	statement string
	original  string
	line      int
}

// CompileSchemaFile shares the host initializer compiler and catalog observer.
func CompileSchemaFile(ctx context.Context, database DatabaseName, marker string, raw []byte) (SchemaInitializer, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	entries, err := schemaEntries(string(raw), true)
	if err != nil {
		return SchemaInitializer{}, err
	}
	hash, err := compileInitializer(ctx, entries)
	if err != nil {
		return SchemaInitializer{}, err
	}
	statements := make([]string, len(entries))
	for i, entry := range entries {
		statements[i] = entry.statement
	}
	if marker == "" {
		marker = "sha256:" + hash[:12]
	}
	a := SchemaInitializer{Definition: SQLiteSchemaDefinition{Database: database, Marker: marker, CatalogSHA256: hash}, Statements: statements}
	if err := a.Validate(ctx); err != nil {
		return SchemaInitializer{}, err
	}
	return a, nil
}

func compileInitializer(ctx context.Context, entries []schemaEntry) (string, error) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return "", err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	for _, entry := range entries {
		if _, err := tx.ExecContext(ctx, entry.statement); err != nil {
			return "", schemaLineError(entry.line)
		}
	}
	if hash, preserved, err := preserveViewColumns(ctx, tx, entries); err != nil {
		return "", schemaLineError(entries[len(entries)-1].line)
	} else if preserved {
		return hash, nil
	}
	hash, err := initializerCatalog(ctx, tx)
	if err != nil || hash == EmptyCatalogSHA256 || finishInitializer(ctx, tx, "compiler", hash) != nil {
		return "", schemaLineError(entries[len(entries)-1].line)
	}
	return hash, nil
}

type SchemaError struct{ Line int }

func (e *SchemaError) Error() string {
	return fmt.Sprintf("schema line %d: unsupported or invalid DDL", e.Line)
}

func schemaLineError(line int) error { return &SchemaError{Line: line} }

func schemaEntries(raw string, terminated bool) ([]schemaEntry, error) {
	return scanSchemaEntries(raw, terminated, validateInitializerEntry)
}

func validateInitializerEntry(entry schemaEntry) error {
	upper := strings.ToUpper(entry.statement)
	if !(strings.HasPrefix(upper, "CREATE TABLE ") || strings.HasPrefix(upper, "CREATE INDEX ") || strings.HasPrefix(upper, "CREATE UNIQUE INDEX ") || strings.HasPrefix(upper, "CREATE VIEW ")) {
		return schemaLineError(entry.line)
	}
	return initializerTableTokens(entry)
}

func initializerTableTokens(entry schemaEntry) error {
	if !strings.HasPrefix(strings.ToUpper(entry.statement), "CREATE TABLE ") {
		return nil
	}
	for _, token := range entry.tokens {
		if strings.EqualFold(token.text, "SELECT") {
			return schemaLineError(entry.line)
		}
	}
	return nil
}

func schemaDDLEntries(raw string, terminated bool) ([]schemaEntry, error) {
	return scanSchemaEntries(raw, terminated, nil)
}

func scanSchemaEntries(raw string, terminated bool, validate func(schemaEntry) error) ([]schemaEntry, error) {
	if len(raw) > maxCatalogBytes || strings.ContainsRune(raw, 0) || !utf8.ValidString(raw) {
		return nil, schemaLineError(1)
	}
	entries := []schemaEntry{}
	tokens := []schemaToken{}
	line := 1
	for i := 0; i < len(raw); {
		next, err := schemaGapEnd(raw, i, line)
		if err != nil {
			return nil, err
		}
		if next != i {
			line += strings.Count(raw[i:next], "\n")
			i = next
			continue
		}
		terminator := raw[i] == ';'
		next = i + 1
		if terminator {
			entries, err = appendTerminatedSchemaEntry(entries, raw, tokens, i, line, terminated, validate)
		} else {
			next, err = schemaTokenEnd(raw, i, line)
		}
		if err != nil {
			return nil, err
		}
		if terminator {
			tokens = nil
		} else {
			tokens = append(tokens, schemaToken{text: raw[i:next], line: line, start: i})
		}
		line += strings.Count(raw[i:next], "\n")
		i = next
	}
	if len(tokens) > 0 {
		if terminated {
			return nil, schemaLineError(tokens[0].line)
		}
		var err error
		entries, err = appendSchemaEntry(entries, raw, tokens, len(raw), line, validate)
		if err != nil {
			return nil, err
		}
	}
	if len(entries) == 0 {
		return nil, schemaLineError(1)
	}
	return entries, nil
}

func appendTerminatedSchemaEntry(entries []schemaEntry, raw string, tokens []schemaToken, end, line int, terminated bool, validate func(schemaEntry) error) ([]schemaEntry, error) {
	if !terminated {
		return nil, schemaLineError(line)
	}
	return appendSchemaEntry(entries, raw, tokens, end, line, validate)
}

func appendSchemaEntry(entries []schemaEntry, raw string, tokens []schemaToken, end, line int, validate func(schemaEntry) error) ([]schemaEntry, error) {
	if len(tokens) == 0 {
		return nil, schemaLineError(line)
	}
	entry := schemaEntry{tokens: tokens, statement: schemaStatement(tokens), original: raw[tokens[0].start:end], line: tokens[0].line}
	if err := validateSchemaEntry(entry, validate); err != nil {
		return nil, err
	}
	entries = append(entries, entry)
	if len(entries) > 128 {
		return nil, schemaLineError(line)
	}
	return entries, nil
}

func validateSchemaEntry(entry schemaEntry, validate func(schemaEntry) error) error {
	if validate == nil {
		return nil
	}
	return validate(entry)
}

func schemaStatement(tokens []schemaToken) string {
	var b strings.Builder
	for i, t := range tokens {
		if i > 0 && t.text != ")" && t.text != "," && t.text != "." && t.text != "(" && tokens[i-1].text != "(" && tokens[i-1].text != "." {
			b.WriteByte(' ')
		}
		b.WriteString(t.text)
	}
	return b.String()
}

func schemaGapEnd(raw string, i, line int) (int, error) {
	if strings.ContainsRune(" \t\r\n\f\v", rune(raw[i])) {
		return i + 1, nil
	}
	if strings.HasPrefix(raw[i:], "--") {
		for i < len(raw) && raw[i] != '\n' {
			i++
		}
		return i, nil
	}
	if !strings.HasPrefix(raw[i:], "/*") {
		return i, nil
	}
	end := strings.Index(raw[i+2:], "*/")
	if end < 0 {
		return 0, schemaLineError(line)
	}
	return i + 2 + end + 2, nil
}

func schemaTokenEnd(raw string, start, line int) (int, error) {
	i, c := start, raw[start]
	// Only a physically adjacent prefix belongs to a blob literal.
	if (c == 'x' || c == 'X') && i+1 < len(raw) && raw[i+1] == '\'' {
		i++
		c = raw[i]
	}
	if c == '\'' || c == '"' || c == '`' || c == '[' {
		return schemaQuotedEnd(raw, i, c, line)
	}
	if (c >= '0' && c <= '9') || (c == '.' && i+1 < len(raw) && raw[i+1] >= '0' && raw[i+1] <= '9') {
		return i + len(schemaNumber.FindString(raw[i:])), nil
	}
	if strings.ContainsRune("(),.+-*/%=<>!|&~", rune(c)) {
		return schemaSymbolEnd(raw, i), nil
	}
	for i < len(raw) && !strings.ContainsRune(" \t\r\n\f\v;(),.+-*/%=<>!|&~'\"`[", rune(raw[i])) {
		i++
	}
	return i, nil
}

func schemaQuotedEnd(raw string, i int, quote byte, line int) (int, error) {
	end := quote
	if quote == '[' {
		end = ']'
	}
	for i++; i < len(raw); {
		if raw[i] != end {
			i++
			continue
		}
		i++
		if quote != '[' && i < len(raw) && raw[i] == end {
			i++
			continue
		}
		return i, nil
	}
	return 0, schemaLineError(line)
}

func schemaSymbolEnd(raw string, i int) int {
	start := i
	i++
	if i < len(raw) && (raw[start:i+1] == "||" || raw[start:i+1] == "<=" || raw[start:i+1] == ">=" || raw[start:i+1] == "<>" || raw[start:i+1] == "!=" || raw[start:i+1] == "==" || raw[start:i+1] == "<<" || raw[start:i+1] == ">>" || raw[start:i+1] == "->") {
		i++
	}
	if raw[start:i] == "->" && i < len(raw) && raw[i] == '>' {
		i++
	}
	return i
}

func initializerEntries(statements []string) ([]schemaEntry, error) {
	if len(statements) == 0 || len(statements) > 128 {
		return nil, ErrInvalid
	}
	entries := make([]schemaEntry, 0, len(statements))
	total := 0
	for _, statement := range statements {
		total += len(statement)
		if total > maxCatalogBytes {
			return nil, ErrInvalid
		}
		parsed, err := schemaEntries(statement, false)
		if err != nil || len(parsed) != 1 {
			return nil, ErrInvalid
		}
		entries = append(entries, parsed[0])
	}
	return entries, nil
}
