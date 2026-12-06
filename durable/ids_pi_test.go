package durable

import "testing"

// pi: packages/durable/src/ids.ts

// idFromNumber and seqFromNumber (ids.ts:4-12) apply an erased brand to a trusted number: the value is unchanged, only the kind differs.
func TestIdFromNumberAndSeqFromNumberKeepTheNumberLikePi(t *testing.T) {
	for _, n := range []int64{0, 1, 42, 1 << 40, -1} {
		if got := IdFromNumber[TaskId](n); int64(got) != n {
			t.Errorf("IdFromNumber[TaskId](%d) = %d", n, got)
		}
		if got := IdFromNumber[ConversationId](n); int64(got) != n {
			t.Errorf("IdFromNumber[ConversationId](%d) = %d", n, got)
		}
		if got := SeqFromNumber(n); int64(got) != n {
			t.Errorf("SeqFromNumber(%d) = %d", n, got)
		}
	}
}

func TestIdentityValidationPlainText12682(t *testing.T) {
	if err := CheckIdentity(IdentityTaskKind, "pi.tool"); err != nil {
		t.Fatalf("plain task kind rejected: %v", err)
	}
	if err := CheckIdentity(IdentityTaskKind, `"leading-quote"`); err != nil {
		t.Fatalf("leading-quote task kind rejected: %v", err)
	}
	if err := CheckIdentity(IdentityRequestID, ""); err == nil {
		t.Fatal("empty request ID accepted")
	}
	if err := CheckIdentity(IdentityDocumentKey, ""); err == nil {
		t.Fatal("empty document key accepted")
	}
	if err := CheckIdentity(IdentityTaskKind, "bad\x00nul"); err == nil {
		t.Fatal("NUL task kind accepted")
	}
	if err := CheckIdentity(IdentityDocumentKind, "bad\xed\xa0\x80surrogate"); err == nil {
		t.Fatal("lone surrogate document kind accepted")
	}
	if got := ToWellFormedString("a\xed\xa0\x80b"); got != "a\ufffdb" {
		t.Fatalf("ToWellFormedString = %q, want %q", got, "a\ufffdb")
	}
}
