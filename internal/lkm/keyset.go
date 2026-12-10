// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package lkm

import (
	"crypto/mldsa"
	"encoding/json"
	"fmt"
	"os"

	"github.com/go-jose/go-jose/v4"
)

// SigningAlgorithm is the only JWS algorithm accepted for signing keys,
// license keys and attestations: ML-DSA-87 as specified in FIPS 204 and RFC 9964.
const SigningAlgorithm = jose.MLDSA87

// signingAlgorithms is the allowlist passed to the JWS parser.
var signingAlgorithms = []jose.SignatureAlgorithm{SigningAlgorithm}

// SigningKeySet represents a JWK Set object for holding
// ML-DSA-87 public keys or a single ML-DSA-87 private key.
type SigningKeySet struct {
	// Issuer is the identifier of the entity that issued the keys.
	// It should be present when the set contains a private key.
	// If the set contains only public keys, this field must be empty.
	Issuer string `json:"issuer,omitempty"`
	// Keys is a list of JSON Web Keys (JWKs) that make up the set.
	Keys []jose.JSONWebKey `json:"keys"`
}

// SigningPublicKey is an envelope for an ML-DSA-87 public key,
// and its key ID.
type SigningPublicKey struct {
	// Key is the ML-DSA-87 public key.
	Key *mldsa.PublicKey

	// KeyID is the unique identifier for the key.
	KeyID string
}

// SigningPrivateKey is an envelope for an ML-DSA-87 private key,
// including its key ID and issuer information.
type SigningPrivateKey struct {
	// Key is the ML-DSA-87 private key.
	Key *mldsa.PrivateKey

	// KeyID is the unique identifier for the key.
	KeyID string

	// Issuer is the identifier of the entity that issued the key.
	Issuer string
}

// NewPublicKeySet creates a new SigningKeySet for holding public keys.
func NewPublicKeySet() *SigningKeySet {
	return &SigningKeySet{
		Keys: []jose.JSONWebKey{},
	}
}

// NewPrivateKeySet creates a new SigningKeySet for holding a private key.
func NewPrivateKeySet(issuer string) *SigningKeySet {
	return &SigningKeySet{
		Issuer: issuer,
		Keys:   []jose.JSONWebKey{},
	}
}

// AddPublicKey adds a new ML-DSA-87 public key to the SigningKeySet.
// The key set is designed to hold multiple public keys.
// It returns ErrKeyAlgNotMLDSA if the key uses a parameter set other than ML-DSA-87.
func (k *SigningKeySet) AddPublicKey(key *mldsa.PublicKey, keyID string) error {
	if k.Issuer != "" {
		return fmt.Errorf("cannot add public key to SigningKeySet with issuer set")
	}

	if !isMLDSA87PublicKey(key) {
		return ErrKeyAlgNotMLDSA
	}

	for _, existingKey := range k.Keys {
		if existingKey.KeyID == keyID {
			return fmt.Errorf("key with ID %s already exists in the set", keyID)
		}
	}

	jwk := jose.JSONWebKey{
		Key:       key,
		KeyID:     keyID,
		Algorithm: string(SigningAlgorithm),
		Use:       UseTypeSig,
	}

	// Prepend the key to the set to ensure the most recent key is first.
	k.Keys = append([]jose.JSONWebKey{jwk}, k.Keys...)
	return nil
}

// AddPrivateKey adds a new ML-DSA-87 private key to the SigningKeySet.
// The key set is designed to hold a single private key.
// It returns ErrKeyAlgNotMLDSA if the key uses a parameter set other than ML-DSA-87.
func (k *SigningKeySet) AddPrivateKey(key *mldsa.PrivateKey, keyID string) error {
	if k.Issuer == "" {
		return fmt.Errorf("issuer must be set before adding a private key")
	}

	if len(k.Keys) > 0 {
		return fmt.Errorf("SigningKeySet already contains a private key, cannot add another")
	}

	if !isMLDSA87PrivateKey(key) {
		return ErrKeyAlgNotMLDSA
	}

	jwk := jose.JSONWebKey{
		Key:       key,
		KeyID:     keyID,
		Algorithm: string(SigningAlgorithm),
		Use:       UseTypeSig,
	}

	k.Keys = append(k.Keys, jwk)
	return nil
}

// ToJSON converts the SigningKeySet to a JSON byte slice.
// ML-DSA keys are serialized as RFC 9964 AKP JWKs,
// with private keys in the 32-byte seed form.
func (k *SigningKeySet) ToJSON() ([]byte, error) {
	return json.MarshalIndent(k, "", "  ")
}

// WriteFile writes the SigningKeySet to the specified file in JSON format.
// If the set contains a private key, it restricts permissions to owner only (0600).
// If the set contains only public keys, it allows read/write for owner and read for others (0644).
// If the file already exists and contains public keys, it appends the new keys to the existing set,
// ensuring no duplicate key IDs are added.
func (k *SigningKeySet) WriteFile(filePath string) error {
	if len(k.Keys) == 0 {
		return ErrKeySetEmpty
	}

	data, err := k.ToJSON()
	if err != nil {
		return err
	}

	// Default permissions for the public key set
	// is readable by everyone, writable by owner (0644).
	perm := os.FileMode(0644)

	if k.Issuer != "" {
		// If the issuer is set we assume this is a private key set
		// and restrict permissions to the owner only (0600).
		perm = os.FileMode(0600)

		// Prevent overwriting existing file with private key set.
		if _, err := os.Stat(filePath); !os.IsNotExist(err) {
			return fmt.Errorf("file %s already exists, refusing to overwrite", filePath)
		}
	} else {
		// For public key set, if the file exists, we append the keys to the existing file.
		if _, err := os.Stat(filePath); !os.IsNotExist(err) {
			existingKeySet, err := SigningKeySetFromFile(filePath)
			if err != nil {
				return fmt.Errorf("failed to read existing key set from file %s: %w", filePath, err)
			}

			if existingKeySet.Issuer != "" {
				return fmt.Errorf("file %s contains a private key set, cannot append public keys", filePath)
			}

			// Check for duplicate key IDs before merging.
			for _, newKey := range k.Keys {
				for _, existingKey := range existingKeySet.Keys {
					if existingKey.KeyID == newKey.KeyID {
						return fmt.Errorf("key with ID %s already exists in file %s", newKey.KeyID, filePath)
					}
				}
			}

			// Merge keys from current set into existing set.
			// Prepend new keys to ensure the most recent keys are first.
			existingKeySet.Keys = append(k.Keys, existingKeySet.Keys...)

			// Serialize the merged key set to JSON.
			data, err = existingKeySet.ToJSON()
			if err != nil {
				return err
			}
		}
	}

	return os.WriteFile(filePath, data, perm)
}

// SigningKeySetFromJSON creates a SigningKeySet from a JSON byte slice.
// Every key in the set must have a unique key ID, the use 'sig',
// the algorithm 'ML-DSA-87' and ML-DSA-87 key material.
func SigningKeySetFromJSON(data []byte) (*SigningKeySet, error) {
	var keySet SigningKeySet
	if err := json.Unmarshal(data, &keySet); err != nil {
		return nil, fmt.Errorf("failed to unmarshal SigningKeySet: %w", err)
	}

	// Validate the key set
	if len(keySet.Keys) == 0 {
		return nil, ErrKeySetEmpty
	}
	if keySet.Issuer != "" && len(keySet.Keys) > 1 {
		return nil, fmt.Errorf("SigningKeySet with issuer %s cannot contain multiple keys", keySet.Issuer)
	}
	seen := make(map[string]struct{}, len(keySet.Keys))
	for _, key := range keySet.Keys {
		if err := validateSigningKey(key); err != nil {
			return nil, err
		}
		if _, ok := seen[key.KeyID]; ok {
			return nil, fmt.Errorf("key with ID %s: %w", key.KeyID, ErrKIDDuplicate)
		}
		seen[key.KeyID] = struct{}{}
	}

	return &keySet, nil
}

// SigningKeySetFromFile reads a SigningKeySet from a JSON file.
func SigningKeySetFromFile(filePath string) (*SigningKeySet, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read from file %s: %w", filePath, err)
	}
	return SigningKeySetFromJSON(data)
}

// PublicKeyFromSet extracts the ML-DSA-87 public key by key ID
// from a byte slice representing a SigningKeySet in JSON format.
func PublicKeyFromSet(data []byte, keyID string) (*SigningPublicKey, error) {
	keySet, err := SigningKeySetFromJSON(data)
	if err != nil {
		return nil, err
	}

	for _, key := range keySet.Keys {
		if key.KeyID == keyID {
			publicKey, ok := key.Key.(*mldsa.PublicKey)
			if !ok {
				return nil, fmt.Errorf("key with ID %s: %w", keyID, ErrKeyNotPublic)
			}

			return &SigningPublicKey{
				Key:   publicKey,
				KeyID: key.KeyID,
			}, nil
		}
	}

	return nil, ErrKeyNotFound
}

// PrivateKeyFromSet extracts the ML-DSA-87 private key
// from a byte slice representing a SigningKeySet in JSON format.
func PrivateKeyFromSet(data []byte) (*SigningPrivateKey, error) {
	keySet, err := SigningKeySetFromJSON(data)
	if err != nil {
		return nil, err
	}

	firstKey := keySet.Keys[0]
	privateKey, ok := firstKey.Key.(*mldsa.PrivateKey)
	if !ok {
		return nil, ErrKeyNotPrivate
	}

	return &SigningPrivateKey{
		Key:    privateKey,
		KeyID:  firstKey.KeyID,
		Issuer: keySet.Issuer,
	}, nil
}

// validateSigningKey checks that the JWK has a key ID, the use 'sig',
// the algorithm 'ML-DSA-87', and holds an ML-DSA-87 public or private key.
func validateSigningKey(jwk jose.JSONWebKey) error {
	if jwk.KeyID == "" {
		return ErrKIDMissing
	}
	if jwk.Use != UseTypeSig {
		return fmt.Errorf("key with ID %s: %w", jwk.KeyID, ErrKeyUseNotSig)
	}
	if jwk.Algorithm != string(SigningAlgorithm) {
		return fmt.Errorf("key with ID %s: %w", jwk.KeyID, ErrKeyAlgNotMLDSA)
	}
	switch key := jwk.Key.(type) {
	case *mldsa.PublicKey:
		if !isMLDSA87PublicKey(key) {
			return fmt.Errorf("key with ID %s: %w", jwk.KeyID, ErrKeyAlgNotMLDSA)
		}
	case *mldsa.PrivateKey:
		if !isMLDSA87PrivateKey(key) {
			return fmt.Errorf("key with ID %s: %w", jwk.KeyID, ErrKeyAlgNotMLDSA)
		}
	default:
		return fmt.Errorf("key with ID %s: %w", jwk.KeyID, ErrKeyAlgNotMLDSA)
	}
	return nil
}

// isMLDSA87PublicKey reports whether key is a non-nil, non-zero ML-DSA-87 public key.
func isMLDSA87PublicKey(key *mldsa.PublicKey) bool {
	return key != nil && *key != (mldsa.PublicKey{}) && key.Parameters() == mldsa.MLDSA87()
}

// isMLDSA87PrivateKey reports whether key is a non-nil, non-zero ML-DSA-87 private key.
func isMLDSA87PrivateKey(key *mldsa.PrivateKey) bool {
	return key != nil && *key != (mldsa.PrivateKey{}) && isMLDSA87PublicKey(key.PublicKey())
}
