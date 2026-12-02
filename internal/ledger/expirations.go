package ledger

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/shopspring/decimal"
)

// Expiration is how one contract finished: the underlying's regular-session
// close on the expiration date. In the money means assigned (calls: close >
// strike; puts: close < strike); OCC auto-exercises contracts a cent or more
// in the money.
type Expiration struct {
	Contract string          `json:"contract"` // ContractKey.String()
	Symbol   string          `json:"symbol"`
	Type     string          `json:"type"`
	Strike   decimal.Decimal `json:"strike"`
	Expiry   string          `json:"expiry"`
	Close    decimal.Decimal `json:"underlying_close"`
	// Outcome is "assigned" or "expired_worthless" (derived from the close and checked on load), or
	// "cash_settled": an index option that settles to cash, with Close the settlement value.
	Outcome string `json:"outcome"`
	Source  string `json:"source"`
}

// Outcome derives assigned / expired_worthless from the close.
func (e Expiration) derive() string {
	itm := (e.Type == "call" && e.Close.GreaterThan(e.Strike)) || (e.Type == "put" && e.Close.LessThan(e.Strike))
	if itm {
		return EndAssigned
	}
	return EndWorthless
}

// ExpirationsFile is history/expirations.json.
type ExpirationsFile struct {
	Doc       string       `json:"_doc"`
	Contracts []Expiration `json:"contracts"`
}

// LoadExpirations reads the file; a missing file is an empty map. Every
// record's stored outcome must agree with its close and strike.
func LoadExpirations(path string) (map[string]Expiration, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]Expiration{}, nil
	}
	if err != nil {
		return nil, err
	}
	return ParseExpirations(path, b)
}

// LoadExpirationsFS is LoadExpirations over a read-only Source view.
func LoadExpirationsFS(fsys fs.FS, name string) (map[string]Expiration, error) {
	b, err := fs.ReadFile(fsys, name)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]Expiration{}, nil
	}
	if err != nil {
		return nil, err
	}
	return ParseExpirations(name, b)
}

// ParseExpirations decodes and checks history/expirations.json; path names it in errors.
func ParseExpirations(path string, b []byte) (map[string]Expiration, error) {
	out := map[string]Expiration{}
	var f ExpirationsFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, e := range f.Contracts {
		key := ContractKey{Symbol: e.Symbol, Type: e.Type, Strike: e.Strike.String(), Expiry: e.Expiry}.String()
		if e.Contract != key {
			return nil, fmt.Errorf("%s: record %q does not match its fields (%s)", path, e.Contract, key)
		}
		if _, err := time.Parse("2006-01-02", e.Expiry); err != nil || !e.Close.IsPositive() {
			return nil, fmt.Errorf("%s: %s needs an expiry date and a positive close", path, key)
		}
		if e.Outcome == EndCashSettled {
			// Whether an underlying settles to cash is the book's fact, not the close's: a record that
			// says so is taken at its word, as long as it has a settlement value (checked above).
		} else if d := e.derive(); e.Outcome != d {
			return nil, fmt.Errorf("%s: %s says %s but a close of %s against a %s strike means %s", path, key, e.Outcome, e.Close, e.Strike, d)
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("%s: %s recorded twice", path, key)
		}
		out[key] = e
	}
	return out, nil
}

// NewExpiration builds a record from a close.
func NewExpiration(k ContractKey, close decimal.Decimal, source string) (Expiration, error) {
	strike, err := decimal.NewFromString(k.Strike)
	if err != nil {
		return Expiration{}, err
	}
	e := Expiration{Contract: k.String(), Symbol: k.Symbol, Type: k.Type, Strike: strike, Expiry: k.Expiry, Close: close, Source: source}
	e.Outcome = e.derive()
	return e, nil
}

// NewCashSettledExpiration builds a record for a cash-settled index option: settlement is the
// index value the contract settled at (the close on the expiration date).
func NewCashSettledExpiration(k ContractKey, settlement decimal.Decimal, source string) (Expiration, error) {
	strike, err := decimal.NewFromString(k.Strike)
	if err != nil {
		return Expiration{}, err
	}
	return Expiration{Contract: k.String(), Symbol: k.Symbol, Type: k.Type, Strike: strike, Expiry: k.Expiry, Close: settlement, Outcome: EndCashSettled, Source: source}, nil
}

// intrinsic is what one share of the contract is worth at the settlement value.
func (e Expiration) intrinsic() decimal.Decimal {
	v := e.Close.Sub(e.Strike)
	if e.Type == "put" {
		v = e.Strike.Sub(e.Close)
	}
	if v.IsNegative() {
		return decimal.Zero
	}
	return v
}

func resolveExpiration(l *Leg, exps map[string]Expiration) {
	e, ok := exps[l.Key.String()]
	if !ok {
		return
	}
	l.End = e.Outcome
	if l.End == EndCashSettled {
		// What is left open settles for its intrinsic value: a short leg pays it, a long leg receives it.
		// It is booked as a closing fill on the expiration date, so every reader of the legs treats it
		// as it treats any other close.
		cash := e.intrinsic().Mul(decimal.NewFromInt(100)).Mul(decimal.NewFromInt(l.OpenQty))
		if !l.Long {
			cash = cash.Neg()
		}
		l.Fills = append(l.Fills, Fill{OrderID: "settlement:" + l.Key.Expiry, OptionID: l.OptionID, Time: l.Key.Expiry + "T00:00:00Z", Effect: "close", Qty: l.OpenQty, Cash: cash})
		l.addCash(cash)
		l.OpenQty = 0
		l.Note = fmt.Sprintf("cash settled at %s: %s $%s settled at %s, intrinsic %s a share", l.Key.Expiry, e.Symbol, e.Strike, e.Close, e.intrinsic())
		return
	}
	if l.End == EndAssigned {
		l.Note = fmt.Sprintf("assigned at expiration: %s closed %s vs %s strike", e.Symbol, e.Close, e.Strike)
	} else {
		l.Note = fmt.Sprintf("expired worthless: %s closed %s vs %s strike", e.Symbol, e.Close, e.Strike)
	}
}

// ExpirationsDoc is the _doc line history/expirations.json is written with.
// The store Source regenerates the file with it, so it must not change
// without re-importing.
const ExpirationsDoc = "How contracts that ran through expiration without a closing order finished: the underlying's regular-session close on the expiration date. In the money = assigned. Append-only; written by `wheel expirations`."
