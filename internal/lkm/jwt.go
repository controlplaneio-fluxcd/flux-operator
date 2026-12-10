// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package lkm

import (
	"errors"
	"fmt"
	"strings"

	"github.com/go-jose/go-jose/v4"
)

// GenerateSignedToken signs the JSON-encoded byte slice using the ML-DSA-87
// SigningPrivateKey and returns a JWT token.
// The returned token contains the KID header set to the private key's KeyID.
func GenerateSignedToken(payload []byte, privateKey *SigningPrivateKey) (string, error) {
	if privateKey == nil {
		return "", ErrPrivateKeyRequired
	}
	if !isMLDSA87PrivateKey(privateKey.Key) {
		return "", ErrKeyAlgNotMLDSA
	}

	// Create the signer options
	signerOpts := jose.SignerOptions{}
	signerOpts.WithType("JWT")

	// Set the KID header to the private key's KeyID
	signerOpts.WithHeader("kid", privateKey.KeyID)

	signer, err := jose.NewSigner(jose.SigningKey{
		Algorithm: SigningAlgorithm,
		Key:       privateKey.Key,
	}, &signerOpts)
	if err != nil {
		return "", fmt.Errorf("failed to create signer: %w", err)
	}

	// Sign the payload
	signedObject, err := signer.Sign(payload)
	if err != nil {
		return "", fmt.Errorf("failed to sign payload: %w", err)
	}

	// Serialize the signed object to a compact JWT string
	jwt, err := signedObject.CompactSerialize()
	if err != nil {
		return "", fmt.Errorf("failed to serialize signed token: %w", err)
	}

	return jwt, nil
}

// VerifySignedToken extracts the public key from the JWKs data using the KID
// from the JWT token, and verifies the JWT signature using the public key.
// It returns the verified payload containing the JWT claims if successful,
// or an error if verification fails.
func VerifySignedToken(jwtData []byte, jwksData []byte) ([]byte, error) {
	jws, kid, err := parseSignedTokenWithKID(jwtData)
	if err != nil {
		return nil, err
	}

	// Read the public key for the specific key ID
	publicKey, err := PublicKeyFromSet(jwksData, kid)
	if errors.Is(err, ErrKeyNotFound) {
		return nil, ErrKIDNotFoundInJWKs
	}
	if err != nil {
		return nil, err
	}

	return verifyParsedToken(jws, kid, publicKey)
}

// PublicKeyForToken returns the public key from the JWKs data
// that matches the KID header of the signed JWT token.
// The token is not verified, the returned key is meant to be
// passed to the verification functions of this package.
func PublicKeyForToken(jwtData []byte, jwksData []byte) (*SigningPublicKey, error) {
	_, kid, err := parseSignedTokenWithKID(jwtData)
	if err != nil {
		return nil, err
	}

	return PublicKeyFromSet(jwksData, kid)
}

// ParseSignedToken parses a signed JWT token in compact format,
// accepting only the SigningAlgorithm. The signature is not verified.
func ParseSignedToken(jwtData []byte) (*jose.JSONWebSignature, error) {
	jws, err := jose.ParseSignedCompact(strings.TrimSpace(string(jwtData)), signingAlgorithms)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrParseToken, err)
	}

	return jws, nil
}

// parseSignedTokenWithKID parses a signed JWT token with ParseSignedToken
// and returns it together with the KID from the protected header.
func parseSignedTokenWithKID(jwtData []byte) (*jose.JSONWebSignature, string, error) {
	jws, err := ParseSignedToken(jwtData)
	if err != nil {
		return nil, "", err
	}

	kid := jws.Signatures[0].Protected.KeyID
	if kid == "" {
		return nil, "", ErrKIDNotFoundInHeaders
	}

	return jws, kid, nil
}

// verifySignedToken parses the signed JWT token and verifies
// its signature with the given public key.
// It returns the verified payload.
func verifySignedToken(jwtData []byte, publicKey *SigningPublicKey) ([]byte, error) {
	jws, kid, err := parseSignedTokenWithKID(jwtData)
	if err != nil {
		return nil, err
	}

	return verifyParsedToken(jws, kid, publicKey)
}

// verifyParsedToken verifies the signature of a token parsed with
// parseSignedTokenWithKID using the given public key.
// The token KID must match the public key ID, and the public key
// must be an ML-DSA-87 key.
func verifyParsedToken(jws *jose.JSONWebSignature, kid string, publicKey *SigningPublicKey) ([]byte, error) {
	if publicKey == nil {
		return nil, ErrPublicKeyRequired
	}
	if kid != publicKey.KeyID {
		return nil, ErrKIDMismatch
	}
	if !isMLDSA87PublicKey(publicKey.Key) {
		return nil, ErrKeyAlgNotMLDSA
	}

	payload, err := jws.Verify(publicKey.Key)
	if err != nil {
		return nil, ErrVerifySig
	}

	return payload, nil
}
