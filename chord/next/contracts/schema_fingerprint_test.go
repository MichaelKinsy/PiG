package contracts_test

import (
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/documents"
)

// TestSchemaFingerprintERNDL1379 ports packages/chord/test/contracts/fingerprint.test.ts (Pi d9babc2a7d, efee093b04).
func TestSchemaFingerprintERNDL1379(t *testing.T) {
	a := contracts.Obj(
		contracts.Prop("id", contracts.Str()),
		contracts.Prop("count", contracts.Int()),
	)
	b := contracts.Obj(
		contracts.Prop("count", contracts.Int()),
		contracts.Prop("id", contracts.Str()),
	)
	fpA, err := contracts.SchemaFingerprint(a, "summary")
	if err != nil {
		t.Fatalf("SchemaFingerprint(a): %v", err)
	}
	fpB, err := contracts.SchemaFingerprint(b, "summary")
	if err != nil {
		t.Fatalf("SchemaFingerprint(b): %v", err)
	}
	if fpA != fpB {
		t.Fatalf("same shape built anew differed: %q != %q", fpA, fpB)
	}

	opt := contracts.Obj(
		contracts.Prop("id", contracts.Str()),
		contracts.Prop("count", contracts.Opt(contracts.Int())),
	)
	fpOpt, err := contracts.SchemaFingerprint(opt, "summary")
	if err != nil {
		t.Fatalf("SchemaFingerprint(opt): %v", err)
	}
	if fpOpt == fpA {
		t.Fatalf("optional and required should differ: %q", fpOpt)
	}

	// DocumentDefinition.Fingerprint equals SchemaFingerprint.
	doc, err := documents.DefineDocument("notes", documents.DocumentOptions{
		Version: 1,
		Schema:  a,
		Initial: func() *delta.JsonObject { return delta.JsonObjectOf("id", "", "count", int64(0)) },
	})
	if err != nil {
		t.Fatalf("DefineDocument: %v", err)
	}
	if doc.Fingerprint != fpA {
		t.Fatalf("doc.Fingerprint = %q, want %q", doc.Fingerprint, fpA)
	}

	// Schema outside vocabulary fails naming the given name.
	if _, err := contracts.SchemaFingerprint(contracts.Schema{}, "bad-summary"); err == nil || !strings.Contains(err.Error(), "bad-summary") {
		t.Fatalf("err = %v, want error naming bad-summary", err)
	}
}
