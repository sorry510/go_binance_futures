package historicalmarket

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strconv"
	"sync"
)

var digestBlocks = sync.Pool{New: func() any { return new([32 << 10]byte) }}

// All trades reconstructed from one archive second share the same first
// five JSON fields. Encode those strings once (including HTML escaping).
// The public Trades path for mixed sources keeps the general JSON encoder.
func archiveSecondDigest(start, end int64, rows []PublicDataTrade) string {
	if len(rows) < 8 {
		return tradeEvidenceHash(start, end, rows)
	}
	first, err := json.Marshal(&rows[0])
	cut := bytes.Index(first, []byte(`,"trade_id":`))
	if err != nil || cut < 0 {
		return tradeEvidenceHash(start, end, rows)
	}
	prefix := first[:cut]
	block := digestBlocks.Get().(*[32 << 10]byte)
	defer digestBlocks.Put(block)
	dst := append(block[:0], `{"start":`...)
	dst = strconv.AppendInt(dst, start, 10)
	dst = append(dst, `,"end":`...)
	dst = strconv.AppendInt(dst, end, 10)
	dst = append(dst, `,"rows":[`...)
	dst = append(dst, first...)
	h := sha256.New()
	for i := 1; i < len(rows); i++ {
		r := &rows[i]
		// Keep encoding/json's exact exponent and invalid-number behavior.
		if !fixedJSONNumber(r.Price) || !fixedJSONNumber(r.Quantity) || !fixedJSONNumber(r.QuoteQuantity) {
			return tradeEvidenceHash(start, end, rows)
		}
		if len(dst)+len(prefix)+256 > cap(dst) {
			_, _ = h.Write(dst)
			dst = dst[:0]
		}
		dst = append(dst, ',')
		dst = append(dst, prefix...)
		dst = append(dst, `,"trade_id":`...)
		dst = strconv.AppendInt(dst, r.TradeID, 10)
		dst = append(dst, `,"trade_time":`...)
		dst = strconv.AppendInt(dst, r.TradeTime, 10)
		dst = append(dst, `,"price":`...)
		dst = strconv.AppendFloat(dst, r.Price, 'f', -1, 64)
		dst = append(dst, `,"quantity":`...)
		dst = strconv.AppendFloat(dst, r.Quantity, 'f', -1, 64)
		dst = append(dst, `,"quote_quantity":`...)
		dst = strconv.AppendFloat(dst, r.QuoteQuantity, 'f', -1, 64)
		dst = append(dst, `,"is_buyer_maker":`...)
		dst = strconv.AppendBool(dst, r.IsBuyerMaker)
		dst = append(dst, '}')
	}
	_, _ = h.Write(append(dst, ']', '}'))
	return hex.EncodeToString(h.Sum(nil))
}

func fixedJSONNumber(x float64) bool {
	a := math.Abs(x)
	return a == 0 || (a >= 1e-6 && a < 1e21)
}
