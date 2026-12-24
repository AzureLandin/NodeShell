package mcpcli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"nodeshell/internal/apperror"
	"reflect"
	"time"
	"unicode/utf8"
)

const (
	defaultResponseQueue = 32
	controlResponseQueue = 16
	maxControlFrame      = 64 << 10
	flushTimeout         = 2 * time.Second
)

var errControlBackpressure = errors.New("MCP stdout control queue is full")

type outboundFrame struct {
	data    []byte
	release func()
}

type outbound struct {
	ctx        context.Context
	control    chan outboundFrame
	tools      chan outboundFrame
	budget     *byteBudget
	frameLimit int
}

func (q *outbound) queueControl(resp rpcResponse) error {
	if q.ctx.Err() != nil {
		return nil
	}
	if jsonBound(resp, maxControlFrame) >= maxControlFrame {
		return errResponseTooLarge
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	frame := outboundFrame{data: append(data, 10)}
	select {
	case <-q.ctx.Done():
		return nil
	case q.control <- frame:
		return nil
	default:
	}
	timer := time.NewTimer(100 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-q.ctx.Done():
		return nil
	case q.control <- frame:
		return nil
	case <-timer.C:
		return errControlBackpressure
	}
}

func (q *outbound) queueTool(ctx context.Context, id json.RawMessage, result any, toolErr error) error {
	// Account for the RPC and MCP wrapper, id, and newline before Marshal.
	// Structured values are JSON encoded into an outer JSON string, which
	// can at most double the already-escaped bytes in that inner JSON.
	bound := jsonBound(id, maxControlFrame) + 192
	if toolErr != nil {
		bound += 64 + quotedSize(toolErr.Error(), q.frameLimit)
	} else if text, ok := result.(string); ok {
		bound += quotedSize(text, q.frameLimit)
	} else {
		bound += 2 * jsonBound(result, q.frameLimit)
	}
	if bound > q.frameLimit {
		if ctx.Err() != nil {
			return nil
		}
		return q.writeResult(id, toolErrorResult(&Error{Code: apperror.Unknown, Message: errResponseTooLarge.Error()}))
	}
	release, err := q.budget.acquire(ctx, bound)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	var body any
	if toolErr != nil {
		body = toolErrorResult(toolErr)
	} else {
		body = textResult(result)
	}
	data, err := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: id, Result: body})
	if err != nil {
		release()
		return err
	}
	if len(data)+1 > bound {
		release()
		return errResponseTooLarge
	}
	select {
	case <-ctx.Done():
		release()
		return nil
	case q.tools <- outboundFrame{data: append(data, 10), release: release}:
		return nil
	}
}

func (q *outbound) writeResult(id json.RawMessage, result any) error {
	return q.queueControl(rpcResponse{JSONRPC: "2.0", ID: id, Result: result})
}

func (q *outbound) writeError(id json.RawMessage, code int, message string) error {
	return q.queueControl(rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: message}})
}

func (q *outbound) write(out io.Writer) error {
	control, tools := q.control, q.tools
	for control != nil || tools != nil {
		if q.ctx.Err() != nil {
			return nil
		}
		// Reserve queue space for control traffic and prefer it over tools.
		var frame outboundFrame
		select {
		case f, ok := <-control:
			if !ok {
				control = nil
				continue
			}
			frame = f
		default:
			select {
			case <-q.ctx.Done():
				return nil
			case f, ok := <-control:
				if !ok {
					control = nil
					continue
				}
				frame = f
			case f, ok := <-tools:
				if !ok {
					tools = nil
					continue
				}
				frame = f
			}
		}
		if q.ctx.Err() != nil {
			if frame.release != nil {
				frame.release()
			}
			return nil
		}
		n, err := out.Write(frame.data)
		if frame.release != nil {
			frame.release()
		}
		if err != nil {
			return err
		}
		if n != len(frame.data) {
			return io.ErrShortWrite
		}
	}
	return nil
}

func quotedSize(s string, limit int) int {
	n := 2
	for len(s) > 0 && n < limit {
		b := s[0]
		if b < utf8.RuneSelf {
			switch b {
			case 34, 92, 8, 9, 10, 12, 13:
				n += 2
			case 38, 60, 62:
				n += 6
			default:
				if b < 32 {
					n += 6
				} else {
					n++
				}
			}
			s = s[1:]
			continue
		}
		r, size := utf8.DecodeRuneInString(s)
		switch {
		case r == utf8.RuneError && size == 1, r == 0x2028, r == 0x2029:
			n += 6
		default:
			n += size
		}
		s = s[size:]
	}
	return min(n, limit)
}

// jsonBound is a capped upper bound for our ordinary JSON DTOs (no custom
// marshalers except RawMessage for the RPC id). It does not allocate a copy
// of a tool result before output budget admission.
func jsonBound(v any, limit int) int { return valueBound(reflect.ValueOf(v), limit, 0) }

func valueBound(v reflect.Value, limit, depth int) int {
	if limit <= 0 || depth > 64 {
		return limit
	}
	if !v.IsValid() {
		return min(4, limit)
	}
	if v.Type() == reflect.TypeFor[json.RawMessage]() {
		return min(6*v.Len()+4, limit)
	}
	child := func(v reflect.Value, rest int) int { return valueBound(v, rest, depth+1) }
	n := 2
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return min(4, limit)
		}
		return child(v.Elem(), limit)
	case reflect.String:
		return quotedSize(v.String(), limit)
	case reflect.Bool:
		return min(5, limit)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		return min(32, limit)
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return min(4+2*v.Len(), limit)
		}
		for i := 0; i < v.Len() && n < limit; i++ {
			n += 1 + child(v.Index(i), limit-n)
		}
	case reflect.Map:
		it := v.MapRange()
		for n < limit && it.Next() {
			n += 2 + child(it.Key(), limit-n)
			n += child(it.Value(), limit-n)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField() && n < limit; i++ {
			f := v.Type().Field(i)
			if !f.IsExported() {
				continue
			}
			n += 8 + len(f.Name) + len(f.Tag.Get("json"))
			n += child(v.Field(i), limit-n)
		}
	default:
		return limit
	}
	return min(max(n, 4), limit)
}
