package auth

// Exports for internal/libpq/client, which computes the other side of the same
// exchanges.

// SASLPrepOrOriginal normalizes a password with SASLprep, or returns it as it
// is when that fails, as both libpq and the server do.
func SASLPrepOrOriginal(password string) string { return saslPrepOrOriginal(password) }

// SCRAMSaltedPassword is scram_SaltedPassword for SCRAM-SHA-256. The password
// must have been through SASLPrepOrOriginal.
func SCRAMSaltedPassword(password string, salt []byte, iterations int) []byte {
	return pbkdf2HMACSHA256([]byte(password), salt, iterations, scramKeyLen)
}

// SCRAMClientKey is scram_ClientKey.
func SCRAMClientKey(saltedPassword []byte) []byte {
	return hmacSHA256(saltedPassword, []byte("Client Key"))
}

// SCRAMServerKey is scram_ServerKey.
func SCRAMServerKey(saltedPassword []byte) []byte {
	return hmacSHA256(saltedPassword, []byte("Server Key"))
}

// HMACSHA256 returns the HMAC-SHA-256 of msg.
func HMACSHA256(key, msg []byte) []byte { return hmacSHA256(key, msg) }

// MD5ChallengeResponse is the client's answer to AuthenticationMD5Password.
func MD5ChallengeResponse(password, user string, salt [4]byte) string {
	return "md5" + md5Hex(md5Hex(password+user)+string(salt[:]))
}
