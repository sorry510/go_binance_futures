package backtest

import (
	"bytes"
	"encoding/json"
	"math"
	"slices"
	"strconv"

	strategyservice "go_binance_futures/service/strategy"
)

// Keep immutable rule fragments local to one run. RawMessage slices have
// disjoint storage and clipped capacities, including repeated null events.
type replayAudit struct {
	hashes map[string]string
	orders map[PendingAction][]byte
	names  map[string][]byte
	page   []byte
}

func (a *replayAudit) hash(code string) string {
	if a.hashes == nil {
		a.hashes = make(map[string]string)
	}
	if h, ok := a.hashes[code]; ok {
		return h
	}
	h := strategyservice.RuleHash(code)
	a.hashes[code] = h
	return h
}
func (a *replayAudit) name(s string) []byte {
	if a.names == nil {
		a.names = make(map[string][]byte)
	}
	if v := a.names[s]; v != nil {
		return v
	}
	v, _ := json.Marshal(s)
	a.names[s] = v
	return v
}
func (a *replayAudit) buffer(n int) []byte {
	if cap(a.page) < n {
		a.page = make([]byte, 0, max(n, 16384))
	}
	return a.page
}
func (a *replayAudit) finish(b []byte) []byte {
	a.page = b[len(b):]
	return b[:len(b):len(b)]
}

// Preserve encoding/json's number spelling. Uncommon exponents and
// non-finite inputs use the original encoder.
func appendAuditFloat(b []byte, v float64) []byte {
	if x := math.Abs(v); x == 0 || (x >= 1e-6 && x < 1e21) {
		return strconv.AppendFloat(b, v, 'f', -1, 64)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return append(b, raw...)
}

type openSignal struct {
	Name      string
	Condition int
}
type closeSignal struct {
	Name   string
	ROI    float64
	Reason string
}
type closedPnL float64

func (a *replayAudit) encode(data any) []byte {
	switch v := data.(type) {
	case nil:
		return a.finish(append(a.buffer(4), "null"...))
	case PendingAction:
		key := v
		key.SignalTime = 0
		if a.orders == nil {
			a.orders = make(map[PendingAction][]byte)
		}
		prefix := a.orders[key]
		if prefix == nil {
			raw, _ := json.Marshal(key)
			end := bytes.LastIndex(raw, []byte(`"SignalTime":0,"MarketCondition":`))
			if end < 0 {
				out, _ := json.Marshal(v)
				return out
			}
			prefix = raw[:end+len(`"SignalTime":`)]
			a.orders[key] = prefix
		}
		b := append(a.buffer(len(prefix)+80), prefix...)
		b = strconv.AppendInt(b, v.SignalTime, 10)
		b = append(b, `,"MarketCondition":`...)
		b = strconv.AppendInt(b, int64(v.MarketCondition), 10)
		return a.finish(append(b, '}'))
	case openSignal:
		name := a.name(v.Name)
		b := append(a.buffer(len(name)+80), `{"market_condition":`...)
		b = strconv.AppendInt(b, int64(v.Condition), 10)
		b = append(b, `,"strategy_name":`...)
		b = append(b, name...)
		return a.finish(append(b, '}'))
	case closeSignal:
		reason, name := a.name(v.Reason), a.name(v.Name)
		b := append(a.buffer(len(name)+len(reason)+96), `{"gate_reason":`...)
		b = append(b, reason...)
		b = append(b, `,"roi":`...)
		b = appendAuditFloat(b, v.ROI)
		if b == nil {
			return nil
		}
		b = append(b, `,"strategy_name":`...)
		b = append(b, name...)
		return a.finish(append(b, '}'))
	case closedPnL:
		b := appendAuditFloat(append(a.buffer(64), `{"net_pnl":`...), float64(v))
		if b == nil {
			return nil
		}
		return a.finish(append(b, '}'))
	}
	raw, _ := json.Marshal(data)
	return raw
}

// Only sustained turnover pays for a second consumer. The producer
// transfers a batch of value snapshots and never mutates its payloads.
type auditBatch struct {
	events [512]AuditEvent
	data   [512]any
	n      int
}
type auditStream struct {
	batch       *auditBatch
	ready, free chan *auditBatch
	done        chan []AuditEvent
}

func newAuditStream(events []AuditEvent, capacity int) *auditStream {
	const depth = 8
	s := &auditStream{ready: make(chan *auditBatch, depth), free: make(chan *auditBatch, depth), done: make(chan []AuditEvent, 1)}
	for i := 0; i < depth; i++ {
		s.free <- new(auditBatch)
	}
	s.batch = <-s.free
	go func() {
		var audit replayAudit
		events = slices.Grow(events, max(0, capacity-len(events)))
		for b := range s.ready {
			for i := 0; i < b.n; i++ {
				e := b.events[i]
				e.Data = audit.encode(b.data[i])
				events = append(events, e)
			}
			clear(b.data[:b.n])
			b.n = 0
			s.free <- b
		}
		s.done <- events
	}()
	return s
}
func (s *auditStream) add(e AuditEvent, data any) {
	b := s.batch
	b.events[b.n], b.data[b.n] = e, data
	b.n++
	if b.n == len(b.events) {
		s.ready <- b
		s.batch = <-s.free
	}
}
func (s *auditStream) close() []AuditEvent {
	if s.batch == nil {
		return nil
	}
	if s.batch.n > 0 {
		s.ready <- s.batch
	}
	s.batch = nil
	close(s.ready)
	return <-s.done
}
