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
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync/atomic"

	"go.lsp.dev/protocol"
)

// traceHandler is a [slog.Handler] that passes records to a base handler and
// also sends them to the client as $/logTrace notifications, as the client's
// trace setting asks.
//
// With the trace set to "messages", records at [slog.LevelInfo] and above are
// sent with their message alone. With "verbose", records at every level are
// sent, and the notification's verbose field holds the record's level and
// attributes.
type traceHandler struct {
	base       slog.Handler
	traceValue *atomic.Pointer[protocol.TraceValue]
	logTrace   func(context.Context, *protocol.LogTraceParams) error
	// with holds the WithAttrs and WithGroup calls made on this handler, to
	// replay when formatting a record's attributes.
	with []func(slog.Handler) slog.Handler
}

// newTraceHandler returns a [traceHandler] that passes records to base and
// sends them to the client with logTrace, as traceValue allows.
func newTraceHandler(
	base slog.Handler,
	traceValue *atomic.Pointer[protocol.TraceValue],
	logTrace func(context.Context, *protocol.LogTraceParams) error,
) *traceHandler {
	return &traceHandler{
		base:       base,
		traceValue: traceValue,
		logTrace:   logTrace,
	}
}

// Enabled implements [slog.Handler].
func (h *traceHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.base.Enabled(ctx, level) || h.traces(level) != protocol.TraceValueOff
}

// Handle implements [slog.Handler].
func (h *traceHandler) Handle(ctx context.Context, record slog.Record) error {
	var baseErr error
	if h.base.Enabled(ctx, record.Level) {
		baseErr = h.base.Handle(ctx, record)
	}
	trace := h.traces(record.Level)
	if trace == protocol.TraceValueOff {
		return baseErr
	}
	params := &protocol.LogTraceParams{Message: record.Message}
	if trace == protocol.TraceValueVerbose {
		verbose := h.formatVerbose(ctx, record)
		params.Verbose = &verbose
	}
	// The notification outlives a cancelled request: the record describes it.
	return errors.Join(baseErr, h.logTrace(context.WithoutCancel(ctx), params))
}

// WithAttrs implements [slog.Handler].
func (h *traceHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return h.withHandler(func(handler slog.Handler) slog.Handler { return handler.WithAttrs(attrs) })
}

// WithGroup implements [slog.Handler].
func (h *traceHandler) WithGroup(name string) slog.Handler {
	return h.withHandler(func(handler slog.Handler) slog.Handler { return handler.WithGroup(name) })
}

func (h *traceHandler) withHandler(with func(slog.Handler) slog.Handler) *traceHandler {
	return &traceHandler{
		base:       with(h.base),
		traceValue: h.traceValue,
		logTrace:   h.logTrace,
		with:       append(slices.Clip(h.with), with),
	}
}

// traces returns the client's trace setting if it asks for records at level,
// and [protocol.TraceValueOff] otherwise.
func (h *traceHandler) traces(level slog.Level) protocol.TraceValue {
	trace := h.traceValue.Load()
	if trace == nil {
		return protocol.TraceValueOff
	}
	switch *trace {
	case protocol.TraceValueVerbose:
		return protocol.TraceValueVerbose
	case protocol.TraceValueMessages:
		if level >= slog.LevelInfo {
			return protocol.TraceValueMessages
		}
	}
	return protocol.TraceValueOff
}

// formatVerbose formats the record's level and attributes, including those
// added by WithAttrs and WithGroup, as space-separated key=value pairs.
func (h *traceHandler) formatVerbose(ctx context.Context, record slog.Record) string {
	var builder strings.Builder
	var handler slog.Handler = slog.NewTextHandler(&builder, &slog.HandlerOptions{
		Level: slog.Level(math.MinInt),
		ReplaceAttr: func(groups []string, attr slog.Attr) slog.Attr {
			if len(groups) == 0 && (attr.Key == slog.TimeKey || attr.Key == slog.MessageKey) {
				return slog.Attr{}
			}
			return attr
		},
	})
	for _, with := range h.with {
		handler = with(handler)
	}
	// A text handler writing to a strings.Builder does not fail.
	_ = handler.Handle(ctx, record)
	return strings.TrimSuffix(builder.String(), "\n")
}
