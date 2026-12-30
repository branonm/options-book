package robinhood

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ScanRow is one row of a preview_scan response: the instrument and the columns the screener reads.
// Robinhood sends every column value as a string, some in scientific notation; only these three are
// read, and none as a number.
type ScanRow struct {
	Symbol    string // ticker
	AssetType string // the "Asset type" column: ETF, STOCK, ...; "" when the column wasn't asked for
	Name      string // the "Name" column: the fund's or company's name
}

// ScanMaxRows is the most rows a preview_scan returns; a total_items above it means the result was cut.
const ScanMaxRows = 200

// ScanRows decodes a preview_scan body (data.result.results, with total_items beside them). Truncated
// is true when more instruments matched than were returned.
func ScanRows(name string, body []byte) (rows []ScanRow, total int, truncated bool, err error) {
	var r struct {
		Data struct {
			Result *struct {
				TotalItems *int `json:"total_items"`
				Results    []struct {
					Ticker  string            `json:"ticker"`
					Columns map[string]string `json:"columns"`
				} `json:"results"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, 0, false, fmt.Errorf("%s: %w", name, err)
	}
	if r.Data.Result == nil || r.Data.Result.TotalItems == nil {
		return nil, 0, false, fmt.Errorf("%s: no data.result.total_items: not a preview_scan response", name)
	}
	for _, x := range r.Data.Result.Results {
		if strings.TrimSpace(x.Ticker) == "" {
			return nil, 0, false, fmt.Errorf("%s: a row has no ticker", name)
		}
		rows = append(rows, ScanRow{Symbol: x.Ticker, AssetType: x.Columns["Asset type"], Name: x.Columns["Name"]})
	}
	total = *r.Data.Result.TotalItems
	return rows, total, total > len(rows), nil
}
