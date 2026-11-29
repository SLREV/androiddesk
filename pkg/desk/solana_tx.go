package desk

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	JupiterV6ProgramID       = "JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4"
	ComputeBudgetProgramID   = "ComputeBudget111111111111111111111111111111"
	SystemProgramID          = "11111111111111111111111111111111"
	TokenProgramID           = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
	Token2022ProgramID       = "TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb"
	AssociatedTokenProgramID = "ATokenGPvbdGVxr1b2hvZbsiqW5xWH25efTNsLJA8knL"
	MemoV2ProgramID          = "MemoSq4gqABAXKb96qnH8TysNcWxMyWCqXgDLGmfcHr"
	MemoV1ProgramID          = "Memo1UhkJRfHyvLMcVucJwxXeuD728EqVDDwQDxFMNo"

	// MaxLamportsRentBuffer permits up to 0.05 SOL for ATA rent / wrapping overhead
	// above the requested swap input lamports, while blocking wallet-drain transfers.
	MaxLamportsRentBuffer uint64 = 50_000_000
)

var allowedSwapPrograms = map[string]bool{
	JupiterV6ProgramID:       true,
	ComputeBudgetProgramID:   true,
	SystemProgramID:          true,
	TokenProgramID:           true,
	Token2022ProgramID:       true,
	AssociatedTokenProgramID: true,
	MemoV2ProgramID:          true,
	MemoV1ProgramID:          true,
}

type parsedSolanaInstruction struct {
	ProgramID      string
	AccountIndexes []byte
	Data           []byte
}

type parsedSolanaTx struct {
	Versioned       bool
	Version         byte
	SigCount        int
	SigOffset       int
	MsgOffset       int
	NumReqSigs      int
	StaticKeys      [][]byte
	StaticKeysB58   []string
	Instructions    []parsedSolanaInstruction
	HasJupiterSwap  bool
	TotalSystemOut  uint64
}

// readCompactU16Strict decodes a canonical Solana compact-u16 (1..3 bytes, value 0..65535).
func readCompactU16Strict(b []byte) (int, int, error) {
	if len(b) == 0 {
		return 0, 0, errors.New("truncated compact-u16")
	}
	b0 := b[0]
	if b0&0x80 == 0 {
		return int(b0), 1, nil
	}
	if len(b) < 2 {
		return 0, 0, errors.New("truncated 2-byte compact-u16")
	}
	b1 := b[1]
	if b1&0x80 == 0 {
		if b1 == 0 {
			return 0, 0, errors.New("non-canonical 2-byte compact-u16")
		}
		return int(b0&0x7f) | (int(b1) << 7), 2, nil
	}
	if len(b) < 3 {
		return 0, 0, errors.New("truncated 3-byte compact-u16")
	}
	b2 := b[2]
	if b2 == 0 || b2 > 3 {
		return 0, 0, errors.New("invalid 3-byte compact-u16")
	}
	return int(b0&0x7f) | (int(b1&0x7f) << 7) | (int(b2) << 14), 3, nil
}

// parseSolanaTransaction decodes a Solana Legacy or Versioned (v0) transaction wire payload.
func parseSolanaTransaction(raw []byte) (*parsedSolanaTx, error) {
	if len(raw) < 68 || len(raw) > 2048 {
		return nil, fmt.Errorf("invalid Solana transaction size: %d", len(raw))
	}
	sigCount, sigOffset, err := readCompactU16Strict(raw)
	if err != nil {
		return nil, fmt.Errorf("signature count: %w", err)
	}
	if sigCount < 1 || sigCount > 16 {
		return nil, fmt.Errorf("unsupported signature count: %d", sigCount)
	}
	msgOffset := sigOffset + sigCount*64
	if msgOffset >= len(raw) {
		return nil, errors.New("transaction truncated before message")
	}

	msg := raw[msgOffset:]
	pos := 0
	tx := &parsedSolanaTx{
		SigCount:  sigCount,
		SigOffset: sigOffset,
		MsgOffset: msgOffset,
	}

	if msg[0]&0x80 != 0 {
		tx.Versioned = true
		tx.Version = msg[0] & 0x7f
		if tx.Version != 0 {
			return nil, fmt.Errorf("unsupported Solana transaction version: %d", tx.Version)
		}
		pos = 1
	}

	if pos+3 > len(msg) {
		return nil, errors.New("truncated message header")
	}
	tx.NumReqSigs = int(msg[pos])
	pos += 3
	if tx.NumReqSigs != sigCount {
		return nil, fmt.Errorf("signature count mismatch: slots=%d required=%d", sigCount, tx.NumReqSigs)
	}

	numKeys, n, err := readCompactU16Strict(msg[pos:])
	if err != nil {
		return nil, fmt.Errorf("account key count: %w", err)
	}
	pos += n
	if numKeys < tx.NumReqSigs || numKeys > 128 || pos+numKeys*32 > len(msg) {
		return nil, errors.New("invalid static account keys section")
	}
	tx.StaticKeys = make([][]byte, numKeys)
	tx.StaticKeysB58 = make([]string, numKeys)
	for i := 0; i < numKeys; i++ {
		key := make([]byte, 32)
		copy(key, msg[pos:pos+32])
		tx.StaticKeys[i] = key
		tx.StaticKeysB58[i] = base58Encode(key)
		pos += 32
	}

	// Recent blockhash (32 bytes)
	if pos+32 > len(msg) {
		return nil, errors.New("truncated recent blockhash")
	}
	pos += 32

	numIx, n, err := readCompactU16Strict(msg[pos:])
	if err != nil {
		return nil, fmt.Errorf("instruction count: %w", err)
	}
	pos += n
	if numIx < 1 || numIx > 64 {
		return nil, fmt.Errorf("invalid instruction count: %d", numIx)
	}

	tx.Instructions = make([]parsedSolanaInstruction, 0, numIx)
	for i := 0; i < numIx; i++ {
		if pos >= len(msg) {
			return nil, errors.New("truncated instruction program id index")
		}
		progIdx := int(msg[pos])
		pos++
		if progIdx >= numKeys {
			return nil, fmt.Errorf("instruction %d references non-static program index %d", i, progIdx)
		}

		accCount, n, err := readCompactU16Strict(msg[pos:])
		if err != nil || pos+n+accCount > len(msg) {
			return nil, fmt.Errorf("instruction %d invalid accounts", i)
		}
		pos += n
		accIdx := append([]byte(nil), msg[pos:pos+accCount]...)
		pos += accCount

		dataLen, n, err := readCompactU16Strict(msg[pos:])
		if err != nil || pos+n+dataLen > len(msg) {
			return nil, fmt.Errorf("instruction %d invalid data", i)
		}
		pos += n
		ixData := append([]byte(nil), msg[pos:pos+dataLen]...)
		pos += dataLen

		tx.Instructions = append(tx.Instructions, parsedSolanaInstruction{
			ProgramID:      tx.StaticKeysB58[progIdx],
			AccountIndexes: accIdx,
			Data:           ixData,
		})
	}

	if tx.Versioned {
		numLookups, n, err := readCompactU16Strict(msg[pos:])
		if err != nil {
			return nil, fmt.Errorf("address table lookup count: %w", err)
		}
		pos += n
		if numLookups > 32 {
			return nil, fmt.Errorf("excessive address table lookups: %d", numLookups)
		}
		for i := 0; i < numLookups; i++ {
			if pos+32 > len(msg) {
				return nil, errors.New("truncated lookup table key")
			}
			pos += 32
			wCount, n, err := readCompactU16Strict(msg[pos:])
			if err != nil || pos+n+wCount > len(msg) {
				return nil, errors.New("truncated lookup writable indexes")
			}
			pos += n + wCount
			rCount, n, err := readCompactU16Strict(msg[pos:])
			if err != nil || pos+n+rCount > len(msg) {
				return nil, errors.New("truncated lookup readonly indexes")
			}
			pos += n + rCount
		}
	}

	if pos != len(msg) {
		return nil, fmt.Errorf("unexpected trailing bytes in transaction message: %d", len(msg)-pos)
	}
	return tx, nil
}

// verifyJupiterSwapTx validates transaction structure, signer identity, program allowlist,
// Jupiter swap presence, and SOL outflow limits before signing.
func verifyJupiterSwapTx(raw []byte, expectedPub ed25519.PublicKey, maxSolLamports uint64) (*parsedSolanaTx, int, error) {
	if len(expectedPub) != ed25519.PublicKeySize {
		return nil, -1, errors.New("invalid expected public key")
	}
	tx, err := parseSolanaTransaction(raw)
	if err != nil {
		return nil, -1, err
	}

	// Fee payer (signer slot 0) must be our wallet.
	if !bytes.Equal(tx.StaticKeys[0], expectedPub) {
		return nil, -1, errors.New("transaction fee payer does not match wallet public key")
	}
	// Ensure our signer key is not duplicated in other signer slots.
	for i := 1; i < tx.NumReqSigs; i++ {
		if bytes.Equal(tx.StaticKeys[i], expectedPub) {
			return nil, -1, errors.New("duplicate wallet signer slot")
		}
	}

	var totalSolOut uint64
	for idx, ix := range tx.Instructions {
		if !allowedSwapPrograms[ix.ProgramID] {
			return nil, -1, fmt.Errorf("instruction %d invokes disallowed program %s", idx, ix.ProgramID)
		}
		if ix.ProgramID == JupiterV6ProgramID {
			tx.HasJupiterSwap = true
		}
		if ix.ProgramID == SystemProgramID {
			if len(ix.Data) < 4 {
				return nil, -1, fmt.Errorf("instruction %d malformed SystemProgram data", idx)
			}
			disc := binary.LittleEndian.Uint32(ix.Data[0:4])
			switch disc {
			case 0, 2: // CreateAccount or Transfer (used for WSOL wrapping / ATA funding)
				if len(ix.Data) < 12 {
					return nil, -1, fmt.Errorf("instruction %d truncated SystemProgram lamports", idx)
				}
				lamports := binary.LittleEndian.Uint64(ix.Data[4:12])
				if totalSolOut > ^uint64(0)-lamports {
					return nil, -1, errors.New("SystemProgram lamports overflow")
				}
				totalSolOut += lamports
			default: // Deny Assign, WithSeed, Nonce, and any unknown SystemProgram opcode
				return nil, -1, fmt.Errorf("instruction %d invokes disallowed SystemProgram opcode %d", idx, disc)
			}
		}
		if ix.ProgramID == TokenProgramID || ix.ProgramID == Token2022ProgramID {
			if len(ix.Data) >= 1 && ix.Data[0] == 6 {
				return nil, -1, fmt.Errorf("instruction %d invokes forbidden SPL SetAuthority", idx)
			}
		}
	}

	if !tx.HasJupiterSwap {
		return nil, -1, errors.New("transaction does not contain a Jupiter v6 swap instruction")
	}
	maxAllowedSol := maxSolLamports + MaxLamportsRentBuffer
	if maxSolLamports > ^uint64(0)-MaxLamportsRentBuffer {
		maxAllowedSol = ^uint64(0)
	}
	if totalSolOut > maxAllowedSol {
		return nil, -1, fmt.Errorf("SystemProgram SOL outflow %d exceeds safety cap %d", totalSolOut, maxAllowedSol)
	}
	tx.TotalSystemOut = totalSolOut
	return tx, 0, nil
}

// verifyAndSignSolanaTx verifies a serialized base64 Jupiter swap transaction and signs it
// with the wallet's Ed25519 key at the verified signer slot.
func (w *WalletClient) verifyAndSignSolanaTx(txB64 string, maxSolLamports uint64) (string, error) {
	w.mu.RLock()
	priv := w.privKey
	pub := w.pubKey
	w.mu.RUnlock()

	if len(priv) != ed25519.PrivateKeySize || len(pub) != ed25519.PublicKeySize {
		return "", errors.New("no Ed25519 private key loaded")
	}
	raw, err := base64.StdEncoding.DecodeString(txB64)
	if err != nil {
		return "", fmt.Errorf("base64 decode tx: %w", err)
	}
	tx, signerSlot, err := verifyJupiterSwapTx(raw, pub, maxSolLamports)
	if err != nil {
		return "", fmt.Errorf("tx verification failed: %w", err)
	}
	msgBytes := raw[tx.MsgOffset:]
	sig := ed25519.Sign(priv, msgBytes)
	sigPos := tx.SigOffset + signerSlot*64
	copy(raw[sigPos:sigPos+64], sig)
	return base64.StdEncoding.EncodeToString(raw), nil
}
