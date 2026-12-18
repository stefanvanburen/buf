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
	"cmp"
	"fmt"
	"slices"

	"github.com/bufbuild/protocompile/experimental/ir"
	"go.lsp.dev/protocol"
)

// getReferenceCodeLenses returns a code lens on each message, enum and
// extension defined in file, showing how many references the workspace makes
// to it, as Find References counts them.
//
// Fields and enum values get no lens: they are rarely referenced, so nearly
// every one would read "0 references".
func getReferenceCodeLenses(file *file) []protocol.CodeLens {
	var lenses []protocol.CodeLens
	for _, symbol := range file.referenceableSymbols {
		switch symbol.ir.Kind() {
		case ir.SymbolKindMessage, ir.SymbolKindEnum, ir.SymbolKindExtension:
		default:
			continue
		}
		count := len(symbol.References(false))
		title := fmt.Sprintf("%d references", count)
		if count == 1 {
			title = "1 reference"
		}
		lenses = append(lenses, protocol.CodeLens{
			Range: symbol.Range(),
			// A command without an identifier is a label the client does not run.
			Command: protocol.Command{Title: title},
		})
	}
	slices.SortFunc(lenses, func(a, b protocol.CodeLens) int {
		return cmp.Or(
			cmp.Compare(a.Range.Start.Line, b.Range.Start.Line),
			cmp.Compare(a.Range.Start.Character, b.Range.Start.Character),
		)
	})
	return lenses
}
