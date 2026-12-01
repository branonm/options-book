package robinhood

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/rh"
)

// AccountDecoder is Robinhood's get_accounts reader (broker.AccountDecoder).
type AccountDecoder struct{}

func init() { broker.RegisterAccountDecoder(AccountDecoder{}) }

func (AccountDecoder) Name() string { return Name }

// Accounts reads get_accounts. An option_level it cannot read as
// "option_level_<n>" is an error, not a guess; null, empty and
// "option_level_0" are level 0.
func (AccountDecoder) Accounts(name string, body []byte) ([]broker.AccountInfo, error) {
	var r rh.AccountsResponse
	if err := rh.DecodeJSON(name, body, &r); err != nil {
		return nil, err
	}
	out := make([]broker.AccountInfo, 0, len(r.Data.Accounts))
	for _, a := range r.Data.Accounts {
		if len(a.AccountNumber) < 4 {
			return nil, fmt.Errorf("%s: an account number is shorter than four characters", name)
		}
		level := 0
		if a.OptionLevel != "" {
			n, err := strconv.Atoi(strings.TrimPrefix(a.OptionLevel, "option_level_"))
			if err != nil || !strings.HasPrefix(a.OptionLevel, "option_level_") {
				return nil, fmt.Errorf("%s: option_level %q is not option_level_<n>", name, a.OptionLevel)
			}
			level = n
		}
		out = append(out, broker.AccountInfo{
			Last4: a.AccountNumber[len(a.AccountNumber)-4:], Type: a.Type, OptionLevel: level,
			Active: a.State == "active" && !a.Deactivated,
		})
	}
	return out, nil
}
