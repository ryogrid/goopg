package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"testing"
)

// The example exchange of RFC 7677, section 3.
func TestSCRAMClientPrimitives(t *testing.T) {
	salt, _ := base64.StdEncoding.DecodeString("W22ZaJ0SNY7soEsUEjb6gQ==")
	msg := []byte("n=user,r=rOprNGfwEbeRWgbNEkqO,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0," +
		"s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096,c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0")
	salted := SCRAMSaltedPassword(SASLPrepOrOriginal("pencil"), salt, 4096)

	clientKey := SCRAMClientKey(salted)
	stored := sha256.Sum256(clientKey)
	proof := HMACSHA256(stored[:], msg)
	for i := range proof {
		proof[i] ^= clientKey[i]
	}
	if got := base64.StdEncoding.EncodeToString(proof); got != "dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ=" {
		t.Errorf("proof %s", got)
	}
	if got := base64.StdEncoding.EncodeToString(HMACSHA256(SCRAMServerKey(salted), msg)); got != "6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4=" {
		t.Errorf("server signature %s", got)
	}
}

func TestMD5ChallengeResponse(t *testing.T) {
	salt := [4]byte{1, 2, 3, 4}
	if !NewMD5Credential("u", "pw").VerifyMD5Challenge("u", salt, MD5ChallengeResponse("pw", "u", salt)) {
		t.Error("the server side does not accept the response")
	}
}
