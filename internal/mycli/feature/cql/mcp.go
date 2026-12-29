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

package cql

import (
	"errors"
	"regexp"
	"strings"
)

// Only statement boundaries matter here. CQL doubles quotes and treats
// backslashes literally. Adjacent quoted pieces therefore work without
// unescaping them. Never substitute tokens into the text sent to the driver.
var cqlBoundaryToken = regexp.MustCompile(`(?s)^(?:\s+|--[^\r\n]*|//[^\r\n]*|/\*.*?\*/|'[^']*'|"[^"]*"|\$\$.*?\$\$|[a-zA-Z0-9_]+|.)`)

// validateMCPStatement admits one CQL statement, including a BEGIN ... BATCH
// with internal delimiters. This check precedes the first-verb READONLY guard,
// so a second statement cannot inherit the classification of a leading SELECT.
func validateMCPStatement(text string) error {
	var first, prev string
	var batch, ended bool
	for text != "" {
		tok := cqlBoundaryToken.FindString(text)
		if tok == "'" || tok == `"` || (tok == "$" && strings.HasPrefix(text, "$$")) ||
			(tok == "/" && strings.HasPrefix(text, "/*")) {
			return errors.New("unterminated CQL quote or comment")
		}
		text = text[len(tok):]
		if strings.TrimSpace(tok) == "" || strings.HasPrefix(tok, "--") || strings.HasPrefix(tok, "//") || strings.HasPrefix(tok, "/*") {
			continue
		}
		if tok == ";" {
			if first != "" && !batch {
				ended = true
			}
			prev = ""
			continue
		}
		if ended {
			return errors.New("multiple statements are not supported by MCP execute_statement")
		}
		if first == "" {
			first = tok
		}
		if strings.EqualFold(first, "BEGIN") && strings.EqualFold(tok, "BATCH") {
			if batch && strings.EqualFold(prev, "APPLY") {
				batch = false
			} else if strings.EqualFold(prev, "BEGIN") || strings.EqualFold(prev, "UNLOGGED") || strings.EqualFold(prev, "COUNTER") {
				batch = true
			}
		}
		prev = tok
	}
	if first == "" {
		return errors.New("no executable CQL statement found")
	}
	if batch {
		return errors.New("unterminated CQL batch")
	}
	return nil
}
