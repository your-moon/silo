package db

import "testing"

// The SCRAM-SHA-256 example of RFC 7677 section 3: user "user", password "pencil".
func TestScramRFC7677(t *testing.T) {
	s := &scramState{user: "user", password: "pencil", nonce: "rOprNGfwEbeRWgbNEkqO"}
	if got := string(s.clientFirst()); got != "n,,n=user,r=rOprNGfwEbeRWgbNEkqO" {
		t.Fatal(got)
	}
	final, err := s.clientFinal("r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096")
	if err != nil {
		t.Fatal(err)
	}
	want := "c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,p=dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ="
	if final != want {
		t.Fatalf("client-final\n got %s\nwant %s", final, want)
	}
	if err := s.verify("v=6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4="); err != nil {
		t.Fatal(err)
	}
	if err := s.verify("v=AAAA"); err == nil {
		t.Fatal("a wrong server signature must be refused")
	}
	if _, err := s.clientFinal("r=other,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096"); err == nil {
		t.Fatal("a server nonce that does not extend ours must be refused")
	}
}

func TestQuoteLit(t *testing.T) {
	if got := quoteLit("it's"); got != "'it''s'" {
		t.Fatal(got)
	}
}

func TestOnlyOurNamesReachSQL(t *testing.T) {
	e := &DockerEngine{}
	for _, n := range []string{"postgres", `x"; DROP DATABASE postgres; --`, "tpl_zz"} {
		if err := e.Drop(nil, n); err == nil { //nolint:staticcheck // the check fails before the context is used
			t.Errorf("Drop(%q) must refuse a name silo db did not make", n)
		}
	}
}
