package client

import (
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/des"
	"crypto/pbkdf2"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"hash"
	"strings"
)

// The reasons are those OpenSSL 3.0 gives for the same problem.
const (
	badDecrypt     = "bad decrypt"
	unsupportedKey = "unsupported"
	noPassphrase   = "processing error" // upstream would ask on the terminal
)

// parsePrivateKey reads a private key file: PEM, possibly encrypted, or DER.
func parsePrivateKey(data []byte, password string) (key crypto.Signer, reason string) {
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		if !strings.HasSuffix(block.Type, "PRIVATE KEY") {
			continue
		}
		der := block.Bytes
		switch {
		case block.Type == "ENCRYPTED PRIVATE KEY":
			if password == "" {
				return nil, noPassphrase
			}
			if der, reason = decryptPKCS8(der, password); reason != "" {
				return nil, reason
			}
		case x509.IsEncryptedPEMBlock(block): //nolint:staticcheck // the format is weak, but in use
			if password == "" {
				return nil, noPassphrase
			}
			var err error
			if der, err = x509.DecryptPEMBlock(block, []byte(password)); err != nil { //nolint:staticcheck // as above
				return nil, badDecrypt
			}
		}
		return parseKeyDER(der)
	}
	return parseKeyDER(data)
}

func parseKeyDER(der []byte) (crypto.Signer, string) {
	if k, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		if s, ok := k.(crypto.Signer); ok {
			return s, ""
		}
		return nil, unsupportedKey
	}
	if k, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return k, ""
	}
	if k, err := x509.ParseECPrivateKey(der); err == nil {
		return k, ""
	}
	return nil, unsupportedKey
}

var (
	oidPBES2      = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 13}
	oidPBKDF2     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 12}
	oidHMACSHA1   = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 7}
	oidHMACSHA256 = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 9}
	oidHMACSHA384 = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 10}
	oidHMACSHA512 = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 11}
	oidDES3CBC    = asn1.ObjectIdentifier{1, 2, 840, 113549, 3, 7}
	oidAES128CBC  = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 2}
	oidAES192CBC  = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 22}
	oidAES256CBC  = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 42}
)

// decryptPKCS8 decrypts an EncryptedPrivateKeyInfo protected with PBES2 and
// PBKDF2, which is what "openssl genpkey" and "openssl pkcs8" write. The
// standard library has no support for it.
func decryptPKCS8(der []byte, password string) (plain []byte, reason string) {
	var info struct {
		Algo pkix.AlgorithmIdentifier
		Data []byte
	}
	var scheme struct{ KDF, Cipher pkix.AlgorithmIdentifier }
	var kdf struct {
		Salt       []byte
		Iterations int
		KeyLength  int                      `asn1:"optional"`
		PRF        pkix.AlgorithmIdentifier `asn1:"optional"`
	}
	var iv []byte
	if _, err := asn1.Unmarshal(der, &info); err != nil || !info.Algo.Algorithm.Equal(oidPBES2) {
		return nil, unsupportedKey
	}
	if _, err := asn1.Unmarshal(info.Algo.Parameters.FullBytes, &scheme); err != nil || !scheme.KDF.Algorithm.Equal(oidPBKDF2) {
		return nil, unsupportedKey
	}
	if _, err := asn1.Unmarshal(scheme.KDF.Parameters.FullBytes, &kdf); err != nil {
		return nil, unsupportedKey
	}
	if _, err := asn1.Unmarshal(scheme.Cipher.Parameters.FullBytes, &iv); err != nil {
		return nil, unsupportedKey
	}

	var prf func() hash.Hash
	switch oid := kdf.PRF.Algorithm; {
	case len(oid) == 0, oid.Equal(oidHMACSHA1):
		prf = sha1.New
	case oid.Equal(oidHMACSHA256):
		prf = sha256.New
	case oid.Equal(oidHMACSHA384):
		prf = sha512.New384
	case oid.Equal(oidHMACSHA512):
		prf = sha512.New
	default:
		return nil, unsupportedKey
	}
	newCipher, keyLen := aes.NewCipher, 0
	switch oid := scheme.Cipher.Algorithm; {
	case oid.Equal(oidAES128CBC):
		keyLen = 16
	case oid.Equal(oidAES192CBC):
		keyLen = 24
	case oid.Equal(oidAES256CBC):
		keyLen = 32
	case oid.Equal(oidDES3CBC):
		newCipher, keyLen = des.NewTripleDESCipher, 24
	default:
		return nil, unsupportedKey
	}
	key, err := pbkdf2.Key(prf, password, kdf.Salt, kdf.Iterations, keyLen)
	if err != nil {
		return nil, unsupportedKey
	}
	block, err := newCipher(key)
	if err != nil {
		return nil, unsupportedKey
	}
	size := block.BlockSize()
	if len(iv) != size || len(info.Data) == 0 || len(info.Data)%size != 0 {
		return nil, badDecrypt
	}
	plain = make([]byte, len(info.Data))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, info.Data)
	pad := int(plain[len(plain)-1])
	if pad == 0 || pad > size {
		return nil, badDecrypt
	}
	for _, b := range plain[len(plain)-pad:] {
		if int(b) != pad {
			return nil, badDecrypt
		}
	}
	return plain[:len(plain)-pad], ""
}
