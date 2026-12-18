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

package buflsp_test

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.lsp.dev/protocol"
)

func TestReferenceCodeLenses(t *testing.T) {
	t.Parallel()

	protoPath, err := filepath.Abs("testdata/code_lens/code_lens.proto")
	require.NoError(t, err)
	clientJSONConn, testURI := setupLSPServer(t, protoPath)
	ctx := t.Context()

	var lenses []protocol.CodeLens
	_, err = clientJSONConn.Call(ctx, protocol.MethodTextDocumentCodeLens, &protocol.CodeLensParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: testURI},
	}, &lenses)
	require.NoError(t, err)

	type lens struct {
		line, character uint32
		title           string
	}
	var actual []lens
	for _, codeLens := range lenses {
		actual = append(actual, lens{codeLens.Range.Start.Line, codeLens.Range.Start.Character, codeLens.Command.Title})
		assert.Empty(t, codeLens.Command.Command, "lens at line %d runs a command", codeLens.Range.Start.Line)

		// Each lens counts what Find References returns for its symbol.
		var references []protocol.Location
		_, err = clientJSONConn.Call(ctx, protocol.MethodTextDocumentReferences, &protocol.ReferenceParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: testURI},
				Position:     codeLens.Range.Start,
			},
			Context: protocol.ReferenceContext{IncludeDeclaration: false},
		}, &references)
		require.NoError(t, err)
		assert.Len(t, references, referenceCount(t, codeLens.Command.Title), "lens at line %d", codeLens.Range.Start.Line)
	}
	assert.Equal(t, []lens{
		{7, 9, "1 reference"},   // label, set as an option on User
		{10, 5, "2 references"}, // Status, in User and in team.proto
		{14, 8, "3 references"}, // User, as GetUser's request and response and in team.proto
		{19, 10, "1 reference"}, // User.Address
		{24, 8, "0 references"}, // Unused
	}, actual)
}

// referenceCount returns the count a reference code lens title shows.
func referenceCount(t *testing.T, title string) int {
	t.Helper()
	var count int
	var noun string
	_, err := fmt.Sscanf(title, "%d %s", &count, &noun)
	require.NoError(t, err)
	return count
}
