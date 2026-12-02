package robinhood

import (
	"strings"
	"testing"
)

func TestIndexesDecodesTheInstrumentID(t *testing.T) {
	got, err := Decoder{}.Indexes("get_indexes", []byte(`{"data":{"indexes":[{"id":"idx-1","symbol":"IDX","name":"Invented Index","state":"active"},{"id":"idx-2","symbol":"OTH","state":"inactive"}]}}`))
	if err != nil || len(got) != 2 || got[0].ID != "idx-1" || got[0].Symbol != "IDX" || got[0].State != "active" || got[1].Symbol != "OTH" {
		t.Errorf("indexes: %+v, %v", got, err)
	}
	if got, err = (Decoder{}).Indexes("get_indexes", []byte(`{"data":{"indexes":[]}}`)); err != nil || len(got) != 0 {
		t.Errorf("an empty list: %+v, %v", got, err)
	}
	if _, err = (Decoder{}).Indexes("get_indexes", []byte(`{"data":`)); err == nil || !strings.Contains(err.Error(), "get_indexes") {
		t.Errorf("a malformed body: %v", err)
	}
}
