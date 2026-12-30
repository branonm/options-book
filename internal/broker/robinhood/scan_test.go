package robinhood

import "testing"

// A synthetic preview_scan body in Robinhood's shape (item 8).
func TestScanRows(t *testing.T) {
	body := []byte(`{"data":{"result":{"total_items":3,"results":[
	 {"ticker":"AAA","instrument_type":"EQUITY","columns":{"Asset type":"ETF","Name":"Synthetic Energy Fund","Last":"5.1e+01"}},
	 {"ticker":"BBB","instrument_type":"EQUITY","columns":{"Asset type":"STOCK","Name":"Synthetic Corp"}}]}},"guide":"x"}`)
	rows, total, cut, err := ScanRows("scan", body)
	if err != nil || total != 3 || !cut || len(rows) != 2 || rows[0] != (ScanRow{"AAA", "ETF", "Synthetic Energy Fund"}) || rows[1].AssetType != "STOCK" {
		t.Fatalf("%+v %d %v %v", rows, total, cut, err)
	}
	if _, _, _, err := ScanRows("scan", []byte(`{"data":{"chains":[]}}`)); err == nil {
		t.Error("a body that isn't a scan was accepted")
	}
}
