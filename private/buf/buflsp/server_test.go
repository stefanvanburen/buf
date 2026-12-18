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
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEscapeMarkdownHTML(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "inline_html",
			input: "a List<Foo> or <b>bold</b>",
			want:  "a List&lt;Foo&gt; or &lt;b&gt;bold&lt;/b&gt;",
		},
		{
			name:  "comparison",
			input: "a > b and c < d",
			want:  "a > b and c < d",
		},
		{
			name:  "code_span",
			input: "use `<b>` or <b>",
			want:  "use `<b>` or &lt;b&gt;",
		},
		{
			name:  "fenced_code_block",
			input: "```proto\nmap<string, int32> m = 1;\nexpression: \"this > 42\"\n```\n",
			want:  "```proto\nmap<string, int32> m = 1;\nexpression: \"this > 42\"\n```\n",
		},
		{
			name:  "autolink",
			input: "see <https://buf.build>",
			want:  "see <https://buf.build>",
		},
		{
			name:  "html_block",
			input: "<div>\n<b>a</b>\n</div>\n",
			want:  "&lt;div&gt;\n&lt;b&gt;a&lt;/b&gt;\n&lt;/div&gt;\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, test.want, escapeMarkdownHTML(test.input))
		})
	}
}
