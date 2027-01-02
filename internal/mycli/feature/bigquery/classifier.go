// Copyright 2026 apstndb
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package bigquery

import (
	"strings"

	"github.com/cloudspannerecosystem/memefish"
	"github.com/cloudspannerecosystem/memefish/token"
)

// bigQueryClassificationCopy returns a classification-only view of sql.
//
// GoogleSQL line comments end at CR or LF, and backspace is whitespace. memefish
// v0.9.0 rejects backspace. It ends line comments at CR, but versions up to
// v0.8.1 did not, so the READONLY guard does not depend on it. Mapping CR to LF
// and backspace to space keeps the token walk conservative (a comment cannot
// hide a later DELETE across a raw CR). The substitutions do not add or remove
// quote, slash, or semicolon bytes. The original SQL is not modified and remains
// the payload passed to BigQuery.
func bigQueryClassificationCopy(sql string) string {
	return strings.NewReplacer("\r", "\n", "\b", " ").Replace(sql)
}

// bigQueryStatementMutates reports whether a BIGQUERY payload should be treated
// as mutating for the READONLY guard.
//
// The classifier is fail-closed and local: it inspects the complete payload
// before client, auth, or job construction. Only scripts whose every nonempty
// semicolon region begins with an unquoted query root (SELECT, WITH, or FROM,
// allowing leading parentheses) are read-only. Empty or comment-only payloads,
// unknown/DML/DDL/procedural roots, lexer errors, and unexpected panics are
// mutating. A positive verdict requires a complete walk to EOF. Pipe CALL/SET/
// DROP inside a query are not statement-root operations and are not blacklisted.
//
// Lexer.NextToken recovers only *memefish.Error and re-panics the rest. For
// example, truncated escapes in memefish v0.8.1 panicked with runtime.Error;
// v0.9.0 returns an error for them. The recover here is classifier-local: any panic becomes unknown/mutating. Do not reuse
// recoverMemefishParserPanic, which deliberately re-panics runtime.Error.
func bigQueryStatementMutates(sql string) (mutating bool) {
	mutating = true
	defer func() {
		if recover() != nil {
			mutating = true
		}
	}()
	return !bigQueryPayloadIsReadOnly(bigQueryClassificationCopy(sql))
}

// overlappingBlockComment is the three-byte sequence memefish v0.9.0 emits as a
// closed comment because skipCommentUntil("*/") starts at the opening slash and
// therefore matches the overlapping "*/" inside "/*/" after one skip.
// GoogleSQL requires a later star-slash closer (cs_comment in googlesql.tm), so
// "/*/ ' */; DELETE ..." still contains a DELETE statement. Rejecting this
// exact lexer comment Raw is fail-closed; it does not ban the same bytes inside
// strings or quoted identifiers.
const overlappingBlockComment = "/*/"

func commentsHaveOverlappingBlock(comments []token.TokenComment) bool {
	for _, c := range comments {
		if c.Raw == overlappingBlockComment {
			return true
		}
	}
	return false
}

func bigQueryPayloadIsReadOnly(sql string) bool {
	lex := &memefish.Lexer{File: &token.File{FilePath: "bigquery-readonly", Buffer: sql}}
	sawQuery := false
	atStart := true
	for n := 0; n <= len(sql)+1; n++ {
		if err := lex.NextToken(); err != nil {
			return false
		}
		if commentsHaveOverlappingBlock(lex.Token.Comments) {
			return false
		}
		switch lex.Token.Kind {
		case token.TokenEOF:
			return sawQuery
		case ";":
			atStart = true
		case token.TokenBad:
			return false
		case "(":
			if atStart {
				continue
			}
		default:
			if atStart {
				if !isBigQueryQueryRoot(lex.Token) {
					return false
				}
				sawQuery = true
				atStart = false
			}
		}
	}
	return false
}

func isBigQueryQueryRoot(tok token.Token) bool {
	switch tok.Kind {
	case "SELECT", "WITH", "FROM":
		return true
	default:
		return false
	}
}
