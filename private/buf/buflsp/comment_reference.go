// Copyright 2020-2026 Buf Technologies, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package buflsp

import (
	"regexp"

	"github.com/bufbuild/protocompile/experimental/ir"
	"go.lsp.dev/protocol"
)

// commentReferenceRegex matches a symbol reference in a comment, such as
// [Rule] or [buf.validate.FieldRules.ignore].
var commentReferenceRegex = regexp.MustCompile(`\[(\.?[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*)\]`)

// getCommentReferenceDefinition returns the location of the symbol that the
// reference in a comment at position names, such as [Rule], or nil if there
// is none.
//
// A reference is resolved like a type name in the file: a name with a
// leading dot is fully qualified, and any other name is looked up in the
// file's package and then in each enclosing package.
func getCommentReferenceDefinition(file *file, position protocol.Position) *protocol.Location {
	if file.ir == nil || file.ir.AST() == nil {
		return nil
	}
	offset := positionToOffset(file, position)
	for _, block := range commentBlocks(file.ir.AST()) {
		textOffset, ok := block.textOffset(offset)
		if !ok {
			continue
		}
		markdown := parseCommentMarkdown(block.text)
		for _, match := range commentReferenceRegex.FindAllStringSubmatchIndex(block.text, -1) {
			if textOffset < match[0] || textOffset >= match[1] || markdown.isSkipped(match[0], match[1]) {
				continue
			}
			symbol := resolveCommentReference(file.ir, ir.FullName(block.text[match[2]:match[3]]))
			if symbol.IsZero() {
				return nil
			}
			span := symbol.Definition()
			return &protocol.Location{
				URI:   FilePathToURI(span.Path()),
				Range: reportSpanToProtocolRange(span),
			}
		}
		return nil
	}
	return nil
}

// resolveCommentReference returns the symbol visible in file that name refers
// to, or zero.
func resolveCommentReference(file *ir.File, name ir.FullName) ir.Symbol {
	if name.Absolute() {
		return file.FindSymbol(name.ToRelative())
	}
	for scope := file.Package(); ; scope = scope.Parent() {
		if symbol := file.FindSymbol(scope.Append(string(name))); !symbol.IsZero() {
			return symbol
		}
		if scope == "" {
			return ir.Symbol{}
		}
	}
}
