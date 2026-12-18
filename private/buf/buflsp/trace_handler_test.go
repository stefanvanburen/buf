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
	"bytes"
	"context"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.lsp.dev/protocol"
)

func TestTraceHandler(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name  string
		trace protocol.TraceValue
		log   func(*slog.Logger)
		// expected is the $/logTrace notifications sent, in order.
		expected []*protocol.LogTraceParams
		// expectedBase is the base handler's output, which logs at Warn and above.
		expectedBase string
	}{
		{
			name:         "off sends nothing",
			trace:        protocol.TraceValueOff,
			log:          func(logger *slog.Logger) { logger.Warn("warned") },
			expectedBase: "level=WARN msg=warned\n",
		},
		{
			name:  "messages sends info and above without attributes",
			trace: protocol.TraceValueMessages,
			log: func(logger *slog.Logger) {
				logger.Debug("debugged")
				logger.Info("informed", slog.Int("count", 1))
				logger.Warn("warned")
			},
			expected: []*protocol.LogTraceParams{
				{Message: "informed"},
				{Message: "warned"},
			},
			expectedBase: "level=WARN msg=warned\n",
		},
		{
			name:  "verbose sends every level with its attributes",
			trace: protocol.TraceValueVerbose,
			log: func(logger *slog.Logger) {
				logger.Debug("debugged", slog.String("method", "textDocument/hover"))
			},
			expected: []*protocol.LogTraceParams{
				{Message: "debugged", Verbose: new("level=DEBUG method=textDocument/hover")},
			},
		},
		{
			name:  "verbose keeps attributes and groups from With",
			trace: protocol.TraceValueVerbose,
			log: func(logger *slog.Logger) {
				logger.With(slog.String("buf_version", "test")).WithGroup("request").Warn("warned", slog.Int("id", 3))
			},
			expected: []*protocol.LogTraceParams{
				{Message: "warned", Verbose: new("level=WARN buf_version=test request.id=3")},
			},
			expectedBase: "level=WARN msg=warned buf_version=test request.id=3\n",
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			var base bytes.Buffer
			var traceValue atomic.Pointer[protocol.TraceValue]
			traceValue.Store(&testCase.trace)
			var sent []*protocol.LogTraceParams
			logger := slog.New(newTraceHandler(
				slog.NewTextHandler(&base, &slog.HandlerOptions{
					Level: slog.LevelWarn,
					ReplaceAttr: func(groups []string, attr slog.Attr) slog.Attr {
						if len(groups) == 0 && attr.Key == slog.TimeKey {
							return slog.Attr{}
						}
						return attr
					},
				}),
				&traceValue,
				func(_ context.Context, params *protocol.LogTraceParams) error {
					sent = append(sent, params)
					return nil
				},
			))
			testCase.log(logger)
			assert.Equal(t, testCase.expected, sent)
			assert.Equal(t, testCase.expectedBase, base.String())
		})
	}
}
