package data

import (
	"strings"
	"unicode/utf8"
)

type migrationStatement struct {
	class StatementClass
	name  string
	table string
}

func classifyMigration(entry schemaEntry) (migrationStatement, error) {
	tokens := entry.tokens
	var statement migrationStatement
	var next int
	switch {
	case migrationKeyword(tokens, 0, "CREATE"):
		statement, next = migrationCreate(tokens)
	case migrationKeyword(tokens, 0, "ALTER") && migrationKeyword(tokens, 1, "TABLE") && migrationKeyword(tokens, 3, "ADD"):
		statement = migrationStatement{class: AddColumn, name: migrationIdentifier(tokens, 2), table: migrationIdentifier(tokens, 2)}
		next = 4
		if migrationKeyword(tokens, next, "COLUMN") {
			next++
		}
		if migrationIdentifier(tokens, next) == "" {
			statement.class = ""
		}
		next++
	}
	if statement.class == "" || statement.name == "" || statement.table == "" || migrationReserved(statement.name) || migrationReserved(statement.table) || statement.class != AddColumn && next >= len(tokens) {
		return migrationStatement{}, migrationRefused("migration_not_additive", entry.line)
	}
	return statement, nil
}

func migrationCreate(tokens []schemaToken) (migrationStatement, int) {
	nameAt := 2
	var class StatementClass
	switch {
	case migrationKeyword(tokens, 1, "TABLE"):
		class = CreateTable
	case migrationKeyword(tokens, 1, "VIEW"):
		class = CreateView
	case migrationKeyword(tokens, 1, "INDEX"):
		class = CreateIndex
	case migrationKeyword(tokens, 1, "UNIQUE") && migrationKeyword(tokens, 2, "INDEX"):
		class = CreateUniqueIndex
		nameAt = 3
	default:
		return migrationStatement{}, 0
	}
	// IF NOT EXISTS must not turn an otherwise additive statement into a no-op.
	if migrationKeyword(tokens, nameAt, "IF") {
		return migrationStatement{}, 0
	}
	name := migrationIdentifier(tokens, nameAt)
	next := nameAt + 1
	table := name
	if class == CreateIndex || class == CreateUniqueIndex {
		if !migrationKeyword(tokens, next, "ON") {
			return migrationStatement{}, 0
		}
		table = migrationIdentifier(tokens, next+1)
		next += 2
	}
	if class != CreateView && !migrationKeyword(tokens, next, "(") {
		return migrationStatement{}, 0
	}
	if class == CreateView && !migrationKeyword(tokens, next, "(") && !migrationKeyword(tokens, next, "AS") {
		return migrationStatement{}, 0
	}
	return migrationStatement{class: class, name: name, table: table}, next
}

func migrationKeyword(tokens []schemaToken, index int, word string) bool {
	return index < len(tokens) && strings.EqualFold(tokens[index].text, word)
}

func migrationIdentifier(tokens []schemaToken, index int) string {
	if index >= len(tokens) {
		return ""
	}
	text := tokens[index].text
	if len(text) < 1 {
		return ""
	}
	if strings.ContainsRune("'\"`[", rune(text[0])) {
		quote := text[:1]
		if quote == "[" {
			return text[1 : len(text)-1]
		}
		return strings.ReplaceAll(text[1:len(text)-1], quote+quote, quote)
	}
	first, _ := utf8.DecodeRuneInString(text)
	if first < 128 && !(first == '_' || first >= 'a' && first <= 'z' || first >= 'A' && first <= 'Z') {
		return ""
	}
	return text
}

func migrationReserved(name string) bool {
	name = strings.ToLower(name)
	return strings.HasPrefix(name, "sqlite_") || strings.HasPrefix(name, "brine_") || strings.HasPrefix(name, "_litestream_")
}

func sqliteIdentifierKey(name string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, name)
}
