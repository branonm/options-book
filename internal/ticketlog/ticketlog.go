// Package ticketlog is the record of the spread tickets that were accepted (item 6, step 5e): what
// was proposed, the exits it set and the loss trigger it recorded, so the check-in can read the
// trigger a position was opened under. It is the create-only `ticket` collection of the store
// (PLAN.md addendum C), regenerated as history/tickets.json for every reader, as expirations are.
//
// It knows nothing of a strategy: a record holds strings and decimals, and the spreads checks
// match it to a position.
package ticketlog

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// KindCreditSpread is the only kind a ticket is recorded for so far: a vertical credit spread.
const KindCreditSpread = "credit_spread"

// Doc is the _doc line history/tickets.json is written with. The store regenerates the file with
// it, so it must not change without re-importing.
const Doc = "Spread tickets that were accepted: what was proposed, the exits it set and the loss trigger it recorded. Append-only; written by the `ticket` tool when a credit spread is accepted."

// Record is one accepted ticket.
type Record struct {
	ID        string `json:"id"` // <account>|<ordinal, 8 digits>
	Account   string `json:"account"`
	Kind      string `json:"kind"`
	CreatedAt string `json:"created_at"` // RFC3339, when the ticket was built

	Underlying    string          `json:"underlying"`
	ShortContract string          `json:"short_contract"` // ledger.ContractKey.String(), e.g. "ABC $100p 2027-01-15"
	LongContract  string          `json:"long_contract"`
	ShortOptionID string          `json:"short_option_id"`
	LongOptionID  string          `json:"long_option_id"`
	Qty           int64           `json:"qty"`
	Limit         decimal.Decimal `json:"limit"`  // net credit per share
	Credit        decimal.Decimal `json:"credit"` // total, limit × qty × multiplier
	TimeInForce   string          `json:"time_in_force"`

	ProfitTarget    decimal.Decimal `json:"profit_target"` // buy-to-close limit per share
	ProfitTargetTIF string          `json:"profit_target_tif"`
	// LossTrigger is the cost to close, per share, at which closing is mandatory. Stated says the
	// ticket gave it; otherwise it is the rules' default multiple of the credit.
	LossTrigger decimal.Decimal `json:"loss_trigger"`
	Stated      bool            `json:"loss_trigger_stated"`

	Modes       []string `json:"modes"`        // the execution modes the ticket offered
	InputSHA256 []string `json:"input_sha256"` // the stored responses it was computed from
}

// File is history/tickets.json.
type File struct {
	Doc     string   `json:"_doc"`
	Tickets []Record `json:"tickets"`
}

var sha = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Check says what is wrong with a record, if anything. A record that cannot say what position it was for,
// or whose exits are not positive, would silently disable the check that reads it.
func (r Record) Check() error {
	switch {
	case r.ID == "" || r.Account == "":
		return errors.New("a ticket needs an id and an account")
	case r.Kind != KindCreditSpread:
		return fmt.Errorf("kind %q is not %s", r.Kind, KindCreditSpread)
	case r.Underlying == "" || r.ShortContract == "" || r.LongContract == "" || r.ShortOptionID == "" || r.LongOptionID == "":
		return errors.New("a ticket needs its underlying and both legs")
	case r.ShortOptionID == r.LongOptionID:
		return errors.New("a spread's legs are the same contract")
	case r.Qty <= 0:
		return errors.New("qty must be > 0")
	case !r.Limit.IsPositive() || !r.Credit.IsPositive():
		return errors.New("a credit spread's limit and credit must be > 0")
	case !r.ProfitTarget.IsPositive() || r.ProfitTargetTIF == "" || r.TimeInForce == "":
		return errors.New("a ticket needs its profit target and time in force")
	case !r.LossTrigger.IsPositive() || !r.LossTrigger.GreaterThan(r.Limit):
		return errors.New("the loss trigger must be positive and above the credit it is a multiple of")
	}
	if _, err := time.Parse(time.RFC3339, r.CreatedAt); err != nil {
		return fmt.Errorf("created_at: %w", err)
	}
	for _, s := range r.InputSHA256 {
		if !sha.MatchString(s) {
			return fmt.Errorf("input_sha256 %q is not a sha256", s)
		}
	}
	return nil
}

// Parse decodes and checks history/tickets.json; path labels errors. Ids must be unique and run in
// the order the tickets were made.
func Parse(path string, b []byte) ([]Record, error) {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	var f File
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	seen := map[string]bool{}
	var last string
	for i, r := range f.Tickets {
		if err := r.Check(); err != nil {
			return nil, fmt.Errorf("%s: ticket %d (%s): %w", path, i+1, r.ID, err)
		}
		if seen[r.ID] {
			return nil, fmt.Errorf("%s: ticket %s recorded twice", path, r.ID)
		}
		seen[r.ID] = true
		if r.CreatedAt < last {
			return nil, fmt.Errorf("%s: ticket %s is dated before the one before it", path, r.ID)
		}
		last = r.CreatedAt
	}
	return f.Tickets, nil
}

// Encode writes the file the store regenerates: indented, newline-terminated.
func Encode(rs []Record) ([]byte, error) {
	if rs == nil {
		rs = []Record{}
	}
	b, err := json.MarshalIndent(File{Doc: Doc, Tickets: rs}, "", "  ")
	return append(b, '\n'), err
}

// LoadFS reads the file from a read-only Source view; a missing file is no tickets.
func LoadFS(fsys fs.FS, name string) ([]Record, error) {
	b, err := fs.ReadFile(fsys, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return Parse(name, b)
}

// For returns the tickets for an account, oldest first.
func For(rs []Record, account string) []Record {
	var out []Record
	for _, r := range rs {
		if r.Account == account {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out
}
