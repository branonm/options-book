package rag

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"
)

type fakeCorrections struct {
	ok  bool
	err error
}

func (f fakeCorrections) Corrections(context.Context) (Source, bool, error) {
	return NewSource("corrections", KindLog, "", []byte("# Corrections\n\n- 2026-12-14 withdraw snapshot x: r\n")), f.ok, f.err
}

func TestManifestCorrections(t *testing.T) {
	m := []byte(`{"corrections": true}`)
	files := Origins{Files: FSFiles(fstest.MapFS{})}
	if _, err := Load(context.Background(), m, files); err == nil || !strings.Contains(err.Error(), "no store") {
		t.Errorf("corrections without a store: %v", err)
	}
	files.Corrections = fakeCorrections{ok: true}
	l, err := Load(context.Background(), m, files)
	if err != nil || len(l.Sources) != 1 || l.Sources[0].Name != "corrections" || l.Sources[0].Kind != KindLog {
		t.Errorf("with corrections: %+v, %v", l, err)
	}
	files.Corrections = fakeCorrections{ok: false}
	if l, err := Load(context.Background(), m, files); err != nil || len(l.Sources) != 0 {
		t.Errorf("none written adds no source: %+v, %v", l, err)
	}
}
