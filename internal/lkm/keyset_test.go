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
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
)

func TestNewPublicKeySet(t *testing.T) {
	g := NewWithT(t)

	keySet := NewPublicKeySet()

	g.Expect(keySet).ToNot(BeNil())
	g.Expect(keySet.Issuer).To(BeEmpty())
	g.Expect(keySet.Keys).To(BeEmpty())
}

func TestNewPrivateKeySet(t *testing.T) {
	g := NewWithT(t)

	issuer := "test-issuer"
	keySet := NewPrivateKeySet(issuer)

	g.Expect(keySet).ToNot(BeNil())
	g.Expect(keySet.Issuer).To(Equal(issuer))
	g.Expect(keySet.Keys).To(BeEmpty())
}

func TestSigningKeySet_AddPublicKey(t *testing.T) {
	g := NewWithT(t)

	// Generate test keys
	publicKey, err := newTestPublicKey()
	g.Expect(err).ToNot(HaveOccurred())

	publicKey2, err := newTestPublicKey()
	g.Expect(err).ToNot(HaveOccurred())

	t.Run("successfully adds public key", func(t *testing.T) {
		g := NewWithT(t)
		keySet := NewPublicKeySet()

		err := keySet.AddPublicKey(publicKey, "key1")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(keySet.Keys).To(HaveLen(1))
		g.Expect(keySet.Keys[0].KeyID).To(Equal("key1"))
		g.Expect(keySet.Keys[0].Key).To(Equal(publicKey))
		g.Expect(keySet.Keys[0].Algorithm).To(Equal("ML-DSA-87"))
		g.Expect(keySet.Keys[0].Use).To(Equal("sig"))
	})

	t.Run("adds multiple public keys", func(t *testing.T) {
		g := NewWithT(t)
		keySet := NewPublicKeySet()

		err := keySet.AddPublicKey(publicKey, "key1")
		g.Expect(err).ToNot(HaveOccurred())

		err = keySet.AddPublicKey(publicKey2, "key2")
		g.Expect(err).ToNot(HaveOccurred())

		g.Expect(keySet.Keys).To(HaveLen(2))
		// Most recent key should be first (prepended)
		g.Expect(keySet.Keys[0].KeyID).To(Equal("key2"))
		g.Expect(keySet.Keys[1].KeyID).To(Equal("key1"))
	})

	t.Run("fails when adding duplicate key ID", func(t *testing.T) {
		g := NewWithT(t)
		keySet := NewPublicKeySet()

		err := keySet.AddPublicKey(publicKey, "key1")
		g.Expect(err).ToNot(HaveOccurred())

		err = keySet.AddPublicKey(publicKey2, "key1")
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("key with ID key1 already exists"))
	})

	t.Run("fails when issuer is set", func(t *testing.T) {
		g := NewWithT(t)
		keySet := NewPrivateKeySet("test-issuer")

		err := keySet.AddPublicKey(publicKey, "key1")
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("cannot add public key to SigningKeySet with issuer set"))
	})
}

func TestSigningKeySet_AddPrivateKey(t *testing.T) {
	g := NewWithT(t)

	// Generate test keys
	privateKey, err := mldsa.GenerateKey(mldsa.MLDSA87())
	g.Expect(err).ToNot(HaveOccurred())

	privateKey2, err := mldsa.GenerateKey(mldsa.MLDSA87())
	g.Expect(err).ToNot(HaveOccurred())

	t.Run("successfully adds private key", func(t *testing.T) {
		g := NewWithT(t)
		keySet := NewPrivateKeySet("test-issuer")

		err := keySet.AddPrivateKey(privateKey, "key1")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(keySet.Keys).To(HaveLen(1))
		g.Expect(keySet.Keys[0].KeyID).To(Equal("key1"))
		g.Expect(keySet.Keys[0].Key).To(Equal(privateKey))
		g.Expect(keySet.Keys[0].Algorithm).To(Equal("ML-DSA-87"))
		g.Expect(keySet.Keys[0].Use).To(Equal("sig"))
	})

	t.Run("fails when issuer is not set", func(t *testing.T) {
		g := NewWithT(t)
		keySet := NewPublicKeySet()

		err := keySet.AddPrivateKey(privateKey, "key1")
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("issuer must be set before adding a private key"))
	})

	t.Run("fails when adding second private key", func(t *testing.T) {
		g := NewWithT(t)
		keySet := NewPrivateKeySet("test-issuer")

		err := keySet.AddPrivateKey(privateKey, "key1")
		g.Expect(err).ToNot(HaveOccurred())

		err = keySet.AddPrivateKey(privateKey2, "key2")
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("SigningKeySet already contains a private key"))
	})
}

func TestSigningKeySet_ToJSON(t *testing.T) {
	g := NewWithT(t)

	publicKey, err := newTestPublicKey()
	g.Expect(err).ToNot(HaveOccurred())

	keySet := NewPublicKeySet()
	err = keySet.AddPublicKey(publicKey, "key1")
	g.Expect(err).ToNot(HaveOccurred())

	jsonData, err := keySet.ToJSON()
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(jsonData).ToNot(BeEmpty())
	g.Expect(string(jsonData)).To(ContainSubstring("\"keys\""))
	g.Expect(string(jsonData)).To(ContainSubstring("\"key1\""))
}

func TestSigningKeySet_WriteFile(t *testing.T) {
	g := NewWithT(t)
	tempDir := t.TempDir()

	privateKey, err := mldsa.GenerateKey(mldsa.MLDSA87())
	g.Expect(err).ToNot(HaveOccurred())
	publicKey := privateKey.PublicKey()

	t.Run("writes public key set to file", func(t *testing.T) {
		g := NewWithT(t)
		keySet := NewPublicKeySet()
		err := keySet.AddPublicKey(publicKey, "key1")
		g.Expect(err).ToNot(HaveOccurred())

		filePath := filepath.Join(tempDir, "public_keys.json")
		err = keySet.WriteFile(filePath)
		g.Expect(err).ToNot(HaveOccurred())

		// Check file exists and has correct permissions
		info, err := os.Stat(filePath)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(info.Mode().Perm()).To(Equal(os.FileMode(0644)))

		// Check file content
		data, err := os.ReadFile(filePath)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(string(data)).To(ContainSubstring("\"key1\""))
	})

	t.Run("writes private key set to file", func(t *testing.T) {
		g := NewWithT(t)
		keySet := NewPrivateKeySet("test-issuer")
		err := keySet.AddPrivateKey(privateKey, "key1")
		g.Expect(err).ToNot(HaveOccurred())

		filePath := filepath.Join(tempDir, "private_keys.json")
		err = keySet.WriteFile(filePath)
		g.Expect(err).ToNot(HaveOccurred())

		// Check file exists and has correct permissions
		info, err := os.Stat(filePath)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(info.Mode().Perm()).To(Equal(os.FileMode(0600)))
	})

	t.Run("prevents overwriting existing private key file", func(t *testing.T) {
		g := NewWithT(t)
		keySet := NewPrivateKeySet("test-issuer")
		err := keySet.AddPrivateKey(privateKey, "key1")
		g.Expect(err).ToNot(HaveOccurred())

		filePath := filepath.Join(tempDir, "existing_private.json")
		// Create existing file
		err = os.WriteFile(filePath, []byte("existing"), 0600)
		g.Expect(err).ToNot(HaveOccurred())

		err = keySet.WriteFile(filePath)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("already exists, refusing to overwrite"))
	})

	t.Run("fails to write empty key set", func(t *testing.T) {
		g := NewWithT(t)
		keySet := NewPublicKeySet()

		filePath := filepath.Join(tempDir, "empty.json")
		err := keySet.WriteFile(filePath)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrKeySetEmpty)).To(BeTrue())
	})

	t.Run("appends new keys to existing public key file", func(t *testing.T) {
		g := NewWithT(t)
		publicKey1, err := newTestPublicKey()
		g.Expect(err).ToNot(HaveOccurred())

		publicKey2, err := newTestPublicKey()
		g.Expect(err).ToNot(HaveOccurred())

		// Create initial key set and write to file
		keySet1 := NewPublicKeySet()
		err = keySet1.AddPublicKey(publicKey1, "key1")
		g.Expect(err).ToNot(HaveOccurred())

		filePath := filepath.Join(tempDir, "append_test.json")
		err = keySet1.WriteFile(filePath)
		g.Expect(err).ToNot(HaveOccurred())

		// Create second key set and append to existing file
		keySet2 := NewPublicKeySet()
		err = keySet2.AddPublicKey(publicKey2, "key2")
		g.Expect(err).ToNot(HaveOccurred())

		err = keySet2.WriteFile(filePath)
		g.Expect(err).ToNot(HaveOccurred())

		// Read the file and verify both keys are present
		finalKeySet, err := SigningKeySetFromFile(filePath)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(finalKeySet.Keys).To(HaveLen(2))

		// Verify the new key is first (most recent)
		g.Expect(finalKeySet.Keys[0].KeyID).To(Equal("key2"))
		g.Expect(finalKeySet.Keys[1].KeyID).To(Equal("key1"))
	})

	t.Run("fails when appending duplicate key ID", func(t *testing.T) {
		g := NewWithT(t)
		publicKey1, err := newTestPublicKey()
		g.Expect(err).ToNot(HaveOccurred())

		publicKey2, err := newTestPublicKey()
		g.Expect(err).ToNot(HaveOccurred())

		// Create initial key set and write to file
		keySet1 := NewPublicKeySet()
		err = keySet1.AddPublicKey(publicKey1, "duplicate-key")
		g.Expect(err).ToNot(HaveOccurred())

		filePath := filepath.Join(tempDir, "duplicate_test.json")
		err = keySet1.WriteFile(filePath)
		g.Expect(err).ToNot(HaveOccurred())

		// Create second key set with same key ID
		keySet2 := NewPublicKeySet()
		err = keySet2.AddPublicKey(publicKey2, "duplicate-key")
		g.Expect(err).ToNot(HaveOccurred())

		// Attempt to append should fail
		err = keySet2.WriteFile(filePath)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("key with ID duplicate-key already exists"))
	})

	t.Run("handles corrupted existing file gracefully", func(t *testing.T) {
		g := NewWithT(t)
		publicKey, err := newTestPublicKey()
		g.Expect(err).ToNot(HaveOccurred())

		// Create a corrupted JSON file
		filePath := filepath.Join(tempDir, "corrupted.json")
		err = os.WriteFile(filePath, []byte("invalid json"), 0644)
		g.Expect(err).ToNot(HaveOccurred())

		// Try to append to corrupted file
		keySet := NewPublicKeySet()
		err = keySet.AddPublicKey(publicKey, "key1")
		g.Expect(err).ToNot(HaveOccurred())

		err = keySet.WriteFile(filePath)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("failed to read existing key set"))
	})
}

func TestSigningKeySetFromJSON(t *testing.T) {
	g := NewWithT(t)

	publicKey, err := newTestPublicKey()
	g.Expect(err).ToNot(HaveOccurred())

	// Create a valid key set and convert to JSON
	originalKeySet := NewPublicKeySet()
	err = originalKeySet.AddPublicKey(publicKey, "key1")
	g.Expect(err).ToNot(HaveOccurred())

	jsonData, err := originalKeySet.ToJSON()
	g.Expect(err).ToNot(HaveOccurred())

	t.Run("successfully parses valid JSON", func(t *testing.T) {
		g := NewWithT(t)
		keySet, err := SigningKeySetFromJSON(jsonData)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(keySet.Keys).To(HaveLen(1))
		g.Expect(keySet.Keys[0].KeyID).To(Equal("key1"))
	})

	t.Run("fails on invalid JSON", func(t *testing.T) {
		g := NewWithT(t)
		_, err := SigningKeySetFromJSON([]byte("invalid json"))
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("failed to unmarshal SigningKeySet"))
	})

	t.Run("fails on empty keys", func(t *testing.T) {
		g := NewWithT(t)
		emptyJSON := []byte(`{"keys": []}`)
		_, err := SigningKeySetFromJSON(emptyJSON)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrKeySetEmpty)).To(BeTrue())
	})

	t.Run("fails on private key set with multiple keys", func(t *testing.T) {
		g := NewWithT(t)
		pub1, err := newTestPublicKey()
		g.Expect(err).ToNot(HaveOccurred())
		pub2, err := newTestPublicKey()
		g.Expect(err).ToNot(HaveOccurred())
		multiKeyJSON := marshalTestKeySet(t, "test",
			testJWK(pub1, "key1", "ML-DSA-87"),
			testJWK(pub2, "key2", "ML-DSA-87"),
		)
		_, err = SigningKeySetFromJSON(multiKeyJSON)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("cannot contain multiple keys"))
	})
}

func TestSigningKeySetFromFile(t *testing.T) {
	g := NewWithT(t)
	tempDir := t.TempDir()

	publicKey, err := newTestPublicKey()
	g.Expect(err).ToNot(HaveOccurred())

	t.Run("successfully reads from file", func(t *testing.T) {
		g := NewWithT(t)
		// Create a key set file
		originalKeySet := NewPublicKeySet()
		err := originalKeySet.AddPublicKey(publicKey, "key1")
		g.Expect(err).ToNot(HaveOccurred())

		filePath := filepath.Join(tempDir, "test_keys.json")
		err = originalKeySet.WriteFile(filePath)
		g.Expect(err).ToNot(HaveOccurred())

		// Read it back
		keySet, err := SigningKeySetFromFile(filePath)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(keySet.Keys).To(HaveLen(1))
		g.Expect(keySet.Keys[0].KeyID).To(Equal("key1"))
	})

	t.Run("fails on non-existent file", func(t *testing.T) {
		g := NewWithT(t)
		_, err := SigningKeySetFromFile(filepath.Join(tempDir, "nonexistent.json"))
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("failed to read"))
	})
}

func TestPublicKeyFromSet(t *testing.T) {
	g := NewWithT(t)

	publicKey1, err := newTestPublicKey()
	g.Expect(err).ToNot(HaveOccurred())

	publicKey2, err := newTestPublicKey()
	g.Expect(err).ToNot(HaveOccurred())

	// Create a key set with multiple keys
	keySet := NewPublicKeySet()
	err = keySet.AddPublicKey(publicKey1, "key1")
	g.Expect(err).ToNot(HaveOccurred())
	err = keySet.AddPublicKey(publicKey2, "key2")
	g.Expect(err).ToNot(HaveOccurred())

	jsonData, err := keySet.ToJSON()
	g.Expect(err).ToNot(HaveOccurred())

	t.Run("successfully extracts existing public key", func(t *testing.T) {
		g := NewWithT(t)
		sigKey, err := PublicKeyFromSet(jsonData, "key1")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(sigKey.KeyID).To(Equal("key1"))
		g.Expect(sigKey.Key.Equal(publicKey1)).To(BeTrue())
	})

	t.Run("fails on non-existent key ID", func(t *testing.T) {
		g := NewWithT(t)
		_, err := PublicKeyFromSet(jsonData, "nonexistent")
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrKeyNotFound)).To(BeTrue())
	})

	t.Run("fails on invalid JSON", func(t *testing.T) {
		g := NewWithT(t)
		_, err := PublicKeyFromSet([]byte("invalid"), "key1")
		g.Expect(err).To(HaveOccurred())
	})
}

func TestPrivateKeyFromSet(t *testing.T) {
	g := NewWithT(t)

	privateKey, err := mldsa.GenerateKey(mldsa.MLDSA87())
	g.Expect(err).ToNot(HaveOccurred())

	// Create a private key set
	keySet := NewPrivateKeySet("test-issuer")
	err = keySet.AddPrivateKey(privateKey, "key1")
	g.Expect(err).ToNot(HaveOccurred())

	jsonData, err := keySet.ToJSON()
	g.Expect(err).ToNot(HaveOccurred())

	t.Run("successfully extracts private key", func(t *testing.T) {
		g := NewWithT(t)
		sigKey, err := PrivateKeyFromSet(jsonData)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(sigKey.KeyID).To(Equal("key1"))
		g.Expect(sigKey.Key.Equal(privateKey)).To(BeTrue())
		g.Expect(sigKey.Issuer).To(Equal("test-issuer"))
	})

	t.Run("fails on invalid JSON", func(t *testing.T) {
		g := NewWithT(t)
		_, err := PrivateKeyFromSet([]byte("invalid"))
		g.Expect(err).To(HaveOccurred())
	})

	t.Run("fails on empty key set", func(t *testing.T) {
		g := NewWithT(t)
		emptyJSON := []byte(`{"keys": []}`)
		_, err := PrivateKeyFromSet(emptyJSON)
		g.Expect(err).To(HaveOccurred())
	})
}

func TestSigningKeySet_AddKey_RejectsOtherParameterSets(t *testing.T) {
	for _, params := range []mldsa.Parameters{mldsa.MLDSA44(), mldsa.MLDSA65()} {
		t.Run(params.String(), func(t *testing.T) {
			g := NewWithT(t)
			privateKey, err := mldsa.GenerateKey(params)
			g.Expect(err).ToNot(HaveOccurred())

			err = NewPublicKeySet().AddPublicKey(privateKey.PublicKey(), "key1")
			g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())

			err = NewPrivateKeySet("test-issuer").AddPrivateKey(privateKey, "key1")
			g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())
		})
	}

	t.Run("nil keys", func(t *testing.T) {
		g := NewWithT(t)
		err := NewPublicKeySet().AddPublicKey(nil, "key1")
		g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())

		err = NewPrivateKeySet("test-issuer").AddPrivateKey(nil, "key1")
		g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())
	})
}

func TestSigningKeySet_PrivateKeySeedForm(t *testing.T) {
	g := NewWithT(t)

	_, privateKeySet, err := NewSigningKeySet("test-issuer")
	g.Expect(err).ToNot(HaveOccurred())

	filePath := filepath.Join(t.TempDir(), "private.jwks")
	g.Expect(privateKeySet.WriteFile(filePath)).To(Succeed())

	info, err := os.Stat(filePath)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(info.Mode().Perm()).To(Equal(os.FileMode(0600)))

	data, err := os.ReadFile(filePath)
	g.Expect(err).ToNot(HaveOccurred())

	var raw struct {
		Keys []struct {
			Kty  string `json:"kty"`
			Alg  string `json:"alg"`
			Pub  string `json:"pub"`
			Priv string `json:"priv"`
		} `json:"keys"`
	}
	g.Expect(json.Unmarshal(data, &raw)).To(Succeed())
	g.Expect(raw.Keys).To(HaveLen(1))
	g.Expect(raw.Keys[0].Kty).To(Equal("AKP"))
	g.Expect(raw.Keys[0].Alg).To(Equal("ML-DSA-87"))

	seed, err := base64.RawURLEncoding.DecodeString(raw.Keys[0].Priv)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(seed).To(HaveLen(mldsa.PrivateKeySize))

	pub, err := base64.RawURLEncoding.DecodeString(raw.Keys[0].Pub)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(pub).To(HaveLen(mldsa.MLDSA87().PublicKeySize()))

	pk, err := PrivateKeyFromSet(data)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(pk.Key.Bytes()).To(Equal(seed))
}

func TestSigningKeySetFromJSON_Rejections(t *testing.T) {
	edPublicKey, edPrivateKey, err := ed25519.GenerateKey(rand.Reader)
	NewWithT(t).Expect(err).ToNot(HaveOccurred())

	mldsa87Key, err := mldsa.GenerateKey(mldsa.MLDSA87())
	NewWithT(t).Expect(err).ToNot(HaveOccurred())

	t.Run("rejects Ed25519 public key set", func(t *testing.T) {
		g := NewWithT(t)
		data := marshalTestKeySet(t, "", testJWK(edPublicKey, "key1", "EdDSA"))

		_, err := SigningKeySetFromJSON(data)
		g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())

		_, err = PublicKeyFromSet(data, "key1")
		g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())
	})

	t.Run("rejects Ed25519 private key set", func(t *testing.T) {
		g := NewWithT(t)
		data := marshalTestKeySet(t, "test-issuer", testJWK(edPrivateKey, "key1", "EdDSA"))

		_, err := SigningKeySetFromJSON(data)
		g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())

		_, err = PrivateKeyFromSet(data)
		g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())
	})

	t.Run("rejects Ed25519 key labeled ML-DSA-87", func(t *testing.T) {
		g := NewWithT(t)
		data := marshalTestKeySet(t, "", testJWK(edPublicKey, "key1", "EdDSA"))
		data = []byte(strings.Replace(string(data), `"EdDSA"`, `"ML-DSA-87"`, 1))

		_, err := SigningKeySetFromJSON(data)
		g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())
	})

	for _, params := range []mldsa.Parameters{mldsa.MLDSA44(), mldsa.MLDSA65()} {
		t.Run("rejects "+params.String()+" keys", func(t *testing.T) {
			g := NewWithT(t)
			privateKey, err := mldsa.GenerateKey(params)
			g.Expect(err).ToNot(HaveOccurred())

			publicData := marshalTestKeySet(t, "", testJWK(privateKey.PublicKey(), "key1", params.String()))
			_, err = SigningKeySetFromJSON(publicData)
			g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())

			privateData := marshalTestKeySet(t, "test-issuer", testJWK(privateKey, "key1", params.String()))
			_, err = PrivateKeyFromSet(privateData)
			g.Expect(errors.Is(err, ErrKeyAlgNotMLDSA)).To(BeTrue())
		})
	}

	t.Run("rejects JWK alg that does not match the key parameter set", func(t *testing.T) {
		g := NewWithT(t)
		privateKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
		g.Expect(err).ToNot(HaveOccurred())

		data := marshalTestKeySet(t, "", testJWK(privateKey.PublicKey(), "key1", "ML-DSA-65"))
		data = []byte(strings.ReplaceAll(string(data), `"ML-DSA-65"`, `"ML-DSA-87"`))

		_, err = SigningKeySetFromJSON(data)
		g.Expect(err).To(MatchError(ContainSubstring("failed to unmarshal SigningKeySet")))
	})

	t.Run("rejects duplicate key IDs", func(t *testing.T) {
		g := NewWithT(t)
		otherKey, err := newTestPublicKey()
		g.Expect(err).ToNot(HaveOccurred())

		data := marshalTestKeySet(t, "",
			testJWK(mldsa87Key.PublicKey(), "key1", "ML-DSA-87"),
			testJWK(otherKey, "key1", "ML-DSA-87"),
		)

		_, err = SigningKeySetFromJSON(data)
		g.Expect(errors.Is(err, ErrKIDDuplicate)).To(BeTrue())
	})

	t.Run("rejects key with encryption use", func(t *testing.T) {
		g := NewWithT(t)
		jwk := testJWK(mldsa87Key.PublicKey(), "key1", "ML-DSA-87")
		jwk.Use = UseTypeEnc
		data := marshalTestKeySet(t, "", jwk)

		_, err := SigningKeySetFromJSON(data)
		g.Expect(errors.Is(err, ErrKeyUseNotSig)).To(BeTrue())
	})

	t.Run("rejects private key in public key lookup", func(t *testing.T) {
		g := NewWithT(t)
		data := marshalTestKeySet(t, "test-issuer", testJWK(mldsa87Key, "key1", "ML-DSA-87"))

		_, err := PublicKeyFromSet(data, "key1")
		g.Expect(errors.Is(err, ErrKeyNotPublic)).To(BeTrue())
	})

	t.Run("rejects public key in private key lookup", func(t *testing.T) {
		g := NewWithT(t)
		data := marshalTestKeySet(t, "", testJWK(mldsa87Key.PublicKey(), "key1", "ML-DSA-87"))

		_, err := PrivateKeyFromSet(data)
		g.Expect(errors.Is(err, ErrKeyNotPrivate)).To(BeTrue())
	})
}
