// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package lkm

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/go-jose/go-jose/v4"
	. "github.com/onsi/gomega"
)

func TestVerifyToken(t *testing.T) {
	t.Run("successfully verifies valid token with JWKs", func(t *testing.T) {
		g := NewWithT(t)
		publicKey, privateKey := genTestKeys(t)
		payload := `{"iss":"test-issuer","sub":"test-subject","aud":"test-audience","iat":1735686000}`

		// Create JWT token
		token, err := GenerateSignedToken([]byte(payload), privateKey)
		g.Expect(err).ToNot(HaveOccurred())

		// Create JWKs containing the public key
		keySet := NewPublicKeySet()
		err = keySet.AddPublicKey(publicKey.Key, publicKey.KeyID)
		g.Expect(err).ToNot(HaveOccurred())
		jwksData, err := keySet.ToJSON()
		g.Expect(err).ToNot(HaveOccurred())

		// Verify the token
		verifiedPayload, err := VerifySignedToken([]byte(token), jwksData)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(string(verifiedPayload)).To(Equal(payload))
	})

	t.Run("verifies token with surrounding whitespace", func(t *testing.T) {
		g := NewWithT(t)
		publicKey, privateKey := genTestKeys(t)
		payload := `{"iss":"test-issuer","sub":"test-subject","aud":"test-audience","iat":1735686000}`

		token, err := GenerateSignedToken([]byte(payload), privateKey)
		g.Expect(err).ToNot(HaveOccurred())

		keySet := NewPublicKeySet()
		err = keySet.AddPublicKey(publicKey.Key, publicKey.KeyID)
		g.Expect(err).ToNot(HaveOccurred())
		jwksData, err := keySet.ToJSON()
		g.Expect(err).ToNot(HaveOccurred())

		verifiedPayload, err := VerifySignedToken([]byte(" "+token+"\n"), jwksData)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(string(verifiedPayload)).To(Equal(payload))
	})

	t.Run("fails with invalid JWT token", func(t *testing.T) {
		g := NewWithT(t)
		publicKey, _ := genTestKeys(t)

		keySet := NewPublicKeySet()
		err := keySet.AddPublicKey(publicKey.Key, publicKey.KeyID)
		g.Expect(err).ToNot(HaveOccurred())
		jwksData, err := keySet.ToJSON()
		g.Expect(err).ToNot(HaveOccurred())

		_, err = VerifySignedToken([]byte("invalid-token"), jwksData)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrParseToken)).To(BeTrue())
	})

	t.Run("fails with token missing signatures", func(t *testing.T) {
		g := NewWithT(t)
		publicKey, _ := genTestKeys(t)

		keySet := NewPublicKeySet()
		err := keySet.AddPublicKey(publicKey.Key, publicKey.KeyID)
		g.Expect(err).ToNot(HaveOccurred())
		jwksData, err := keySet.ToJSON()
		g.Expect(err).ToNot(HaveOccurred())

		// Create a malformed JWT token (just base64 header and payload, no signature)
		malformedToken := "eyJhbGciOiJNTC1EU0EtODciLCJ0eXAiOiJKV1QifQ.eyJpc3MiOiJ0ZXN0LWlzc3VlciJ9"

		_, err = VerifySignedToken([]byte(malformedToken), jwksData)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrParseToken)).To(BeTrue())
	})

	t.Run("fails with token missing kid header", func(t *testing.T) {
		g := NewWithT(t)
		publicKey, privateKey := genTestKeys(t)

		// Create a private key without KeyID to generate token without kid header
		privateKeyNoKID := &SigningPrivateKey{
			Key:    privateKey.Key,
			KeyID:  "", // Empty KeyID
			Issuer: privateKey.Issuer,
		}

		payload := `{"iss":"test-issuer","sub":"test-subject"}`
		token, err := GenerateSignedToken([]byte(payload), privateKeyNoKID)
		g.Expect(err).ToNot(HaveOccurred())

		keySet := NewPublicKeySet()
		err = keySet.AddPublicKey(publicKey.Key, publicKey.KeyID)
		g.Expect(err).ToNot(HaveOccurred())
		jwksData, err := keySet.ToJSON()
		g.Expect(err).ToNot(HaveOccurred())

		_, err = VerifySignedToken([]byte(token), jwksData)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrKIDNotFoundInHeaders)).To(BeTrue())
	})

	t.Run("fails with kid not found in JWKs", func(t *testing.T) {
		g := NewWithT(t)
		publicKey, privateKey := genTestKeys(t)
		payload := `{"iss":"test-issuer","sub":"test-subject"}`

		// Create JWT token
		token, err := GenerateSignedToken([]byte(payload), privateKey)
		g.Expect(err).ToNot(HaveOccurred())

		// Create JWKs with different key ID
		differentPublicKey := &SigningPublicKey{
			Key:   publicKey.Key,
			KeyID: "different-key-id", // Different key ID
		}
		keySet := NewPublicKeySet()
		err = keySet.AddPublicKey(differentPublicKey.Key, differentPublicKey.KeyID)
		g.Expect(err).ToNot(HaveOccurred())
		jwksData, err := keySet.ToJSON()
		g.Expect(err).ToNot(HaveOccurred())

		_, err = VerifySignedToken([]byte(token), jwksData)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrKIDNotFoundInJWKs)).To(BeTrue())
	})

	t.Run("fails with wrong public key", func(t *testing.T) {
		g := NewWithT(t)
		_, privateKey := genTestKeys(t)
		wrongPublicKey, _ := genTestKeys(t) // Generate a different key pair
		payload := `{"iss":"test-issuer","sub":"test-subject"}`

		// Create JWT token with one private key
		token, err := GenerateSignedToken([]byte(payload), privateKey)
		g.Expect(err).ToNot(HaveOccurred())

		// Create JWKs with the wrong public key but same KeyID
		wrongPublicKey.KeyID = privateKey.KeyID
		keySet := NewPublicKeySet()
		err = keySet.AddPublicKey(wrongPublicKey.Key, wrongPublicKey.KeyID)
		g.Expect(err).ToNot(HaveOccurred())
		jwksData, err := keySet.ToJSON()
		g.Expect(err).ToNot(HaveOccurred())

		_, err = VerifySignedToken([]byte(token), jwksData)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrVerifySig)).To(BeTrue())
	})

	t.Run("fails with invalid JWKs data", func(t *testing.T) {
		g := NewWithT(t)
		_, privateKey := genTestKeys(t)
		payload := `{"iss":"test-issuer","sub":"test-subject"}`

		token, err := GenerateSignedToken([]byte(payload), privateKey)
		g.Expect(err).ToNot(HaveOccurred())

		invalidJWKs := []byte(`{"invalid": "jwks"}`)
		_, err = VerifySignedToken([]byte(token), invalidJWKs)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrKeySetEmpty)).To(BeTrue())
	})
}

func TestGenerateJWT(t *testing.T) {
	t.Run("successfully generates JWT token", func(t *testing.T) {
		g := NewWithT(t)
		_, privateKey := genTestKeys(t)
		payload := []byte(`{"iss":"test-issuer","sub":"test-subject","aud":"test-audience"}`)

		token, err := GenerateSignedToken(payload, privateKey)

		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(token).ToNot(BeEmpty())

		// JWT should have 3 parts separated by dots
		g.Expect(strings.Count(token, ".")).To(Equal(2))
	})

	t.Run("fails with nil private key", func(t *testing.T) {
		g := NewWithT(t)
		payload := []byte(`{"iss":"test-issuer"}`)

		token, err := GenerateSignedToken(payload, nil)

		g.Expect(err).To(HaveOccurred())
		g.Expect(token).To(BeEmpty())
		g.Expect(errors.Is(err, ErrPrivateKeyRequired)).To(BeTrue())
	})

	t.Run("handles empty payload", func(t *testing.T) {
		g := NewWithT(t)
		_, privateKey := genTestKeys(t)
		payload := []byte("")

		token, err := GenerateSignedToken(payload, privateKey)

		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(token).ToNot(BeEmpty())
		g.Expect(strings.Count(token, ".")).To(Equal(2))
	})

	t.Run("handles large payload", func(t *testing.T) {
		g := NewWithT(t)
		_, privateKey := genTestKeys(t)

		// Create a large JSON payload
		largeData := strings.Repeat("test", 10000)
		payload := []byte(`{"iss":"test-issuer","data":"` + largeData + `"}`)

		token, err := GenerateSignedToken(payload, privateKey)

		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(token).ToNot(BeEmpty())
		g.Expect(strings.Count(token, ".")).To(Equal(2))
	})
}

func TestVerifySignedToken_Rejections(t *testing.T) {
	payload := []byte(`{"iss":"test-issuer","sub":"test-subject"}`)
	publicKey, privateKey := genTestKeys(t)
	jwksData := marshalTestKeySet(t, "", testJWK(publicKey.Key, publicKey.KeyID, string(SigningAlgorithm)))

	t.Run("rejects EdDSA signed token", func(t *testing.T) {
		g := NewWithT(t)
		_, edPrivateKey, err := ed25519.GenerateKey(rand.Reader)
		g.Expect(err).ToNot(HaveOccurred())
		token := signTestToken(t, jose.EdDSA, edPrivateKey, publicKey.KeyID, payload)

		_, err = VerifySignedToken([]byte(token), jwksData)
		g.Expect(errors.Is(err, ErrParseToken)).To(BeTrue())

		_, err = PublicKeyForToken([]byte(token), jwksData)
		g.Expect(errors.Is(err, ErrParseToken)).To(BeTrue())

		_, err = GetLicenseFromToken([]byte(token), publicKey)
		g.Expect(errors.Is(err, ErrParseToken)).To(BeTrue())
	})

	for _, tc := range []struct {
		alg    jose.SignatureAlgorithm
		params mldsa.Parameters
	}{
		{jose.MLDSA44, mldsa.MLDSA44()},
		{jose.MLDSA65, mldsa.MLDSA65()},
	} {
		t.Run("rejects "+string(tc.alg)+" signed token", func(t *testing.T) {
			g := NewWithT(t)
			key, err := mldsa.GenerateKey(tc.params)
			g.Expect(err).ToNot(HaveOccurred())
			token := signTestToken(t, tc.alg, key, publicKey.KeyID, payload)

			_, err = VerifySignedToken([]byte(token), jwksData)
			g.Expect(errors.Is(err, ErrParseToken)).To(BeTrue())

			_, err = GetLicenseFromToken([]byte(token), publicKey)
			g.Expect(errors.Is(err, ErrParseToken)).To(BeTrue())
		})

	}

	t.Run("rejects ML-DSA-87 signed token with other header alg", func(t *testing.T) {
		g := NewWithT(t)
		token, err := GenerateSignedToken(payload, privateKey)
		g.Expect(err).ToNot(HaveOccurred())

		for _, alg := range []string{"ML-DSA-65", "EdDSA", "none"} {
			modified := replaceTestTokenAlg(t, token, string(SigningAlgorithm), alg)
			_, err = VerifySignedToken([]byte(modified), jwksData)
			g.Expect(errors.Is(err, ErrParseToken)).To(BeTrue(), alg)
		}
	})

	t.Run("rejects unknown kid", func(t *testing.T) {
		g := NewWithT(t)
		otherKey, err := mldsa.GenerateKey(mldsa.MLDSA87())
		g.Expect(err).ToNot(HaveOccurred())
		token, err := GenerateSignedToken(payload, &SigningPrivateKey{Key: otherKey, KeyID: "unknown-kid"})
		g.Expect(err).ToNot(HaveOccurred())

		_, err = VerifySignedToken([]byte(token), jwksData)
		g.Expect(errors.Is(err, ErrKIDNotFoundInJWKs)).To(BeTrue())

		_, err = PublicKeyForToken([]byte(token), jwksData)
		g.Expect(errors.Is(err, ErrKeyNotFound)).To(BeTrue())

		_, err = GetLicenseFromToken([]byte(token), publicKey)
		g.Expect(errors.Is(err, ErrKIDMismatch)).To(BeTrue())
	})

	t.Run("does not fall back to other keys in the set", func(t *testing.T) {
		g := NewWithT(t)
		otherPublicKey, otherPrivateKey := genTestKeys(t)
		otherPrivateKey.KeyID = "other-kid"
		token, err := GenerateSignedToken(payload, otherPrivateKey)
		g.Expect(err).ToNot(HaveOccurred())

		// The set holds the signing key under a different kid.
		data := marshalTestKeySet(t, "",
			testJWK(publicKey.Key, "other-kid", string(SigningAlgorithm)),
			testJWK(otherPublicKey.Key, "test-key-id", string(SigningAlgorithm)),
		)
		_, err = VerifySignedToken([]byte(token), data)
		g.Expect(errors.Is(err, ErrVerifySig)).To(BeTrue())
	})

	t.Run("rejects JWKs with Ed25519 key for the token kid", func(t *testing.T) {
		g := NewWithT(t)
		edPublicKey, _, err := ed25519.GenerateKey(rand.Reader)
		g.Expect(err).ToNot(HaveOccurred())
		token, err := GenerateSignedToken(payload, privateKey)
		g.Expect(err).ToNot(HaveOccurred())

		data := marshalTestKeySet(t, "", testJWK(edPublicKey, privateKey.KeyID, "EdDSA"))
		_, err = VerifySignedToken([]byte(token), data)
		g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())

		_, err = PublicKeyForToken([]byte(token), data)
		g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())
	})

	t.Run("rejects ML-DSA-87 header with non ML-DSA-87 public key", func(t *testing.T) {
		g := NewWithT(t)
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		g.Expect(err).ToNot(HaveOccurred())

		header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ML-DSA-87","kid":"test-key-id","typ":"JWT"}`))
		signingInput := header + "." + base64.RawURLEncoding.EncodeToString(payload)
		sig, err := key.Sign(nil, []byte(signingInput), nil)
		g.Expect(err).ToNot(HaveOccurred())
		token := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)

		_, err = GetLicenseFromToken([]byte(token), &SigningPublicKey{Key: key.PublicKey(), KeyID: "test-key-id"})
		g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())
	})

	t.Run("rejects nil and zero-value public keys", func(t *testing.T) {
		g := NewWithT(t)
		token, err := GenerateSignedToken(payload, privateKey)
		g.Expect(err).ToNot(HaveOccurred())

		for _, key := range []*mldsa.PublicKey{nil, {}} {
			_, err = GetLicenseFromToken([]byte(token), &SigningPublicKey{Key: key, KeyID: privateKey.KeyID})
			g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())
		}
	})

	t.Run("rejects signing with non ML-DSA-87 private key", func(t *testing.T) {
		g := NewWithT(t)
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		g.Expect(err).ToNot(HaveOccurred())

		_, err = GenerateSignedToken(payload, &SigningPrivateKey{Key: key, KeyID: "kid"})
		g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())
	})

	t.Run("signs with ML-DSA-87 header", func(t *testing.T) {
		g := NewWithT(t)
		token, err := GenerateSignedToken(payload, privateKey)
		g.Expect(err).ToNot(HaveOccurred())

		jws, err := ParseSignedToken([]byte(token))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(jws.Signatures[0].Protected.Algorithm).To(Equal("ML-DSA-87"))
		g.Expect(jws.Signatures[0].Protected.KeyID).To(Equal(privateKey.KeyID))
	})
}

// genTestKeys generates a test ML-DSA-87 SigningPublicKey and SigningPrivateKey pair.
func genTestKeys(t *testing.T) (*SigningPublicKey, *SigningPrivateKey) {
	g := NewWithT(t)

	privateKey, err := mldsa.GenerateKey(mldsa.MLDSA87())
	g.Expect(err).ToNot(HaveOccurred())

	return &SigningPublicKey{
		Key:   privateKey.PublicKey(),
		KeyID: "test-key-id",
	}, &SigningPrivateKey{
		Key:    privateKey,
		KeyID:  "test-key-id",
		Issuer: "test-issuer",
	}
}

// newTestPublicKey generates an ML-DSA-87 public key.
func newTestPublicKey() (*mldsa.PublicKey, error) {
	privateKey, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		return nil, err
	}
	return privateKey.PublicKey(), nil
}

// testJWK returns a signing JWK for the given key, key ID and algorithm.
func testJWK(key any, keyID, alg string) jose.JSONWebKey {
	return jose.JSONWebKey{
		Key:       key,
		KeyID:     keyID,
		Algorithm: alg,
		Use:       UseTypeSig,
	}
}

// marshalTestKeySet returns the JSON encoding of a key set
// with the given issuer and keys, bypassing validation.
func marshalTestKeySet(t *testing.T, issuer string, keys ...jose.JSONWebKey) []byte {
	t.Helper()
	data, err := json.Marshal(SigningKeySet{Issuer: issuer, Keys: keys})
	NewWithT(t).Expect(err).ToNot(HaveOccurred())
	return data
}

// signTestToken signs the payload with the given algorithm and key
// and returns a compact JWT with the kid header set.
func signTestToken(t *testing.T, alg jose.SignatureAlgorithm, key any, kid string, payload []byte) string {
	t.Helper()
	g := NewWithT(t)
	opts := jose.SignerOptions{}
	opts.WithType("JWT")
	opts.WithHeader("kid", kid)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: key}, &opts)
	g.Expect(err).ToNot(HaveOccurred())
	obj, err := signer.Sign(payload)
	g.Expect(err).ToNot(HaveOccurred())
	token, err := obj.CompactSerialize()
	g.Expect(err).ToNot(HaveOccurred())
	return token
}

// replaceTestTokenAlg rewrites the alg value in the protected header
// of a compact JWT, keeping the payload and signature.
func replaceTestTokenAlg(t *testing.T, token, from, to string) string {
	t.Helper()
	g := NewWithT(t)
	parts := strings.Split(token, ".")
	g.Expect(parts).To(HaveLen(3))
	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	g.Expect(err).ToNot(HaveOccurred())
	newHeader := strings.Replace(string(header), `"alg":"`+from+`"`, `"alg":"`+to+`"`, 1)
	g.Expect(newHeader).ToNot(Equal(string(header)))
	parts[0] = base64.RawURLEncoding.EncodeToString([]byte(newHeader))
	return strings.Join(parts, ".")
}
