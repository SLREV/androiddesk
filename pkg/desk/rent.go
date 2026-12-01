package desk

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// splCloseAccountIx is the SPL Token / Token-2022 instruction index for CloseAccount.
	splCloseAccountIx byte = 9
	// maxCloseAccountsPerTx keeps a rent-reclaim transaction comfortably below the 1232-byte
	// packet limit while batching many AccountsClose instructions per fee payment.
	maxCloseAccountsPerTx = 12
	// maxRentSweepTxs bounds a single manual sweep so a huge wallet cannot spam the RPC.
	maxRentSweepTxs = 6
)

// TokenAccountInfo is one SPL token account (ATA) owned by the wallet.
type TokenAccountInfo struct {
	Account   string `json:"account"`
	Mint      string `json:"mint"`
	ProgramID string `json:"program_id"`
	Amount    uint64 `json:"amount"`
	Lamports  uint64 `json:"lamports"`
}

// RentReclaimResult summarizes a rent-reclaim sweep.
type RentReclaimResult struct {
	Closed            int      `json:"closed"`
	Simulated         int      `json:"simulated"`
	ReclaimedLamports uint64   `json:"reclaimed_lamports"`
	ReclaimedSOL      float64  `json:"reclaimed_sol"`
	Signatures        []string `json:"signatures"`
	FailedBatches     int      `json:"failed_batches"`
	LastError         string   `json:"last_error,omitempty"`
	Live              bool     `json:"live"`
}

// ListTokenAccountsContext enumerates every SPL token account owned by the wallet for both the
// legacy Token program and Token-2022, including zero-balance accounts holding reclaimable rent.
func (w *WalletClient) ListTokenAccountsContext(ctx context.Context, owner string) ([]TokenAccountInfo, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil, errors.New("owner pubkey kosong")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	type parsedAccount struct {
		Pubkey  string `json:"pubkey"`
		Account struct {
			Lamports uint64 `json:"lamports"`
			Data     struct {
				Parsed struct {
					Info struct {
						Mint        string `json:"mint"`
						State       string `json:"state"`
						TokenAmount struct {
							Amount string `json:"amount"`
						} `json:"tokenAmount"`
					} `json:"info"`
				} `json:"parsed"`
			} `json:"data"`
		} `json:"account"`
	}

	out := make([]TokenAccountInfo, 0, 16)
	for _, programID := range []string{TokenProgramID, Token2022ProgramID} {
		raw, err := w.rpcCallContext(ctx, "getTokenAccountsByOwner", []any{
			owner,
			map[string]any{"programId": programID},
			map[string]any{"encoding": "jsonParsed"},
		})
		if err != nil {
			return nil, err
		}
		var res struct {
			Value []parsedAccount `json:"value"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, err
		}
		for _, acc := range res.Value {
			if acc.Pubkey == "" {
				continue
			}
			var amount uint64
			if n, err := strconv.ParseUint(strings.TrimSpace(acc.Account.Data.Parsed.Info.TokenAmount.Amount), 10, 64); err == nil {
				amount = n
			}
			out = append(out, TokenAccountInfo{
				Account:   acc.Pubkey,
				Mint:      acc.Account.Data.Parsed.Info.Mint,
				ProgramID: programID,
				Amount:    amount,
				Lamports:  acc.Account.Lamports,
			})
		}
	}
	return out, nil
}

func appendCompactU16(dst []byte, v uint16) []byte {
	switch {
	case v < 0x80:
		return append(dst, byte(v))
	case v < 0x4000:
		return append(dst, byte(v)|0x80, byte(v>>7))
	default:
		return append(dst, byte(v)|0x80, byte(v>>7)|0x80, byte(v>>14))
	}
}

// buildCloseAccountsTx builds a legacy transaction that closes each token account and returns the
// reclaimed rent to the wallet. It is deliberately minimal: one signer (the wallet), N
// SPL/Token-2022 CloseAccount instructions, no SOL outflow, no Jupiter instruction.
func buildCloseAccountsTx(owner ed25519.PublicKey, accounts []TokenAccountInfo, blockhash []byte) ([]byte, error) {
	if len(owner) != ed25519.PublicKeySize {
		return nil, errors.New("owner key tidak valid")
	}
	if len(accounts) == 0 || len(accounts) > maxCloseAccountsPerTx {
		return nil, fmt.Errorf("jumlah akun tidak valid: %d", len(accounts))
	}
	if len(blockhash) != 32 {
		return nil, errors.New("blockhash tidak valid")
	}

	programs := make([]string, 0, 2)
	seenProgram := map[string]bool{}
	for _, acc := range accounts {
		if acc.ProgramID != TokenProgramID && acc.ProgramID != Token2022ProgramID {
			return nil, fmt.Errorf("program token tidak didukung: %s", acc.ProgramID)
		}
		if acc.Amount != 0 {
			return nil, fmt.Errorf("akun %s masih berisi token", acc.Account)
		}
		if !seenProgram[acc.ProgramID] {
			seenProgram[acc.ProgramID] = true
			programs = append(programs, acc.ProgramID)
		}
	}

	msg := make([]byte, 0, 64+len(accounts)*40)
	// Header: 1 required signature, 0 read-only signers, len(programs) read-only unsigned keys.
	msg = append(msg, 1, 0, byte(len(programs)))
	msg = appendCompactU16(msg, uint16(1+len(accounts)+len(programs)))
	msg = append(msg, owner...)

	accountIndex := make(map[string]byte, len(accounts))
	for i, acc := range accounts {
		key, err := base58Decode(acc.Account)
		if err != nil || len(key) != 32 {
			return nil, fmt.Errorf("akun token tidak valid: %s", acc.Account)
		}
		if _, dup := accountIndex[acc.Account]; dup {
			return nil, fmt.Errorf("akun token duplikat: %s", acc.Account)
		}
		accountIndex[acc.Account] = byte(1 + i)
		msg = append(msg, key...)
	}
	programIndex := make(map[string]byte, len(programs))
	for i, pid := range programs {
		key, err := base58Decode(pid)
		if err != nil || len(key) != 32 {
			return nil, fmt.Errorf("program id tidak valid: %s", pid)
		}
		programIndex[pid] = byte(1 + len(accounts) + i)
		msg = append(msg, key...)
	}

	msg = append(msg, blockhash...)
	msg = appendCompactU16(msg, uint16(len(accounts)))
	for _, acc := range accounts {
		msg = append(msg, programIndex[acc.ProgramID])
		msg = appendCompactU16(msg, 3) // account, destination, owner
		msg = append(msg, accountIndex[acc.Account], 0, 0)
		msg = appendCompactU16(msg, 1)
		msg = append(msg, splCloseAccountIx)
	}
	if len(msg)+65 > 1232 {
		return nil, errors.New("transaksi close terlalu besar")
	}

	raw := make([]byte, 0, 1+64+len(msg))
	raw = append(raw, 1)                    // one signature slot
	raw = append(raw, make([]byte, 64)...)  // placeholder, filled after signing
	raw = append(raw, msg...)
	return raw, nil
}

// verifyCloseAccountsTx re-parses a rent-reclaim transaction and enforces that it only closes the
// wallet's own token accounts, always returning rent to the wallet itself.
func verifyCloseAccountsTx(raw []byte, expectedPub ed25519.PublicKey) (*parsedSolanaTx, error) {
	if len(expectedPub) != ed25519.PublicKeySize {
		return nil, errors.New("invalid expected public key")
	}
	tx, err := parseSolanaTransaction(raw)
	if err != nil {
		return nil, err
	}
	if len(tx.StaticKeys) == 0 || !bytes.Equal(tx.StaticKeys[0], expectedPub) {
		return nil, errors.New("transaction fee payer does not match wallet public key")
	}
	if tx.NumReqSigs != 1 {
		return nil, fmt.Errorf("unexpected signer count: %d", tx.NumReqSigs)
	}
	closes := 0
	for idx, ix := range tx.Instructions {
		if ix.ProgramID != TokenProgramID && ix.ProgramID != Token2022ProgramID {
			return nil, fmt.Errorf("instruction %d invokes disallowed program %s", idx, ix.ProgramID)
		}
		if len(ix.Data) != 1 || ix.Data[0] != splCloseAccountIx {
			return nil, fmt.Errorf("instruction %d is not an SPL CloseAccount", idx)
		}
		if len(ix.AccountIndexes) != 3 {
			return nil, fmt.Errorf("instruction %d has an invalid account list", idx)
		}
		acct, dest, ownerIdx := ix.AccountIndexes[0], ix.AccountIndexes[1], ix.AccountIndexes[2]
		if int(dest) != 0 || int(ownerIdx) != 0 {
			return nil, fmt.Errorf("instruction %d must return the rent to the wallet", idx)
		}
		if int(acct) == 0 || int(acct) >= len(tx.StaticKeys) {
			return nil, fmt.Errorf("instruction %d has an invalid token account", idx)
		}
		closes++
	}
	if closes == 0 {
		return nil, errors.New("transaction does not close any token account")
	}
	if closes > maxCloseAccountsPerTx {
		return nil, fmt.Errorf("too many close instructions: %d", closes)
	}
	return tx, nil
}

// signCloseAccountsTx verifies and signs a locally built rent-reclaim transaction.
func (w *WalletClient) signCloseAccountsTx(raw []byte) (string, error) {
	w.mu.RLock()
	priv := w.privKey
	pub := w.pubKey
	w.mu.RUnlock()

	if len(priv) != ed25519.PrivateKeySize || len(pub) != ed25519.PublicKeySize {
		return "", errors.New("no Ed25519 private key loaded")
	}
	tx, err := verifyCloseAccountsTx(raw, pub)
	if err != nil {
		return "", fmt.Errorf("tx verification failed: %w", err)
	}
	sig := ed25519.Sign(priv, raw[tx.MsgOffset:])
	copy(raw[tx.SigOffset:tx.SigOffset+64], sig)
	return base64.StdEncoding.EncodeToString(raw), nil
}

func (w *WalletClient) latestBlockhashContext(ctx context.Context) ([]byte, error) {
	raw, err := w.rpcCallContext(ctx, "getLatestBlockhash", []any{
		map[string]any{"commitment": "confirmed"},
	})
	if err != nil {
		return nil, err
	}
	var res struct {
		Value struct {
			Blockhash string `json:"blockhash"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	hash, err := base58Decode(strings.TrimSpace(res.Value.Blockhash))
	if err != nil || len(hash) != 32 {
		return nil, errors.New("blockhash tidak valid dari RPC")
	}
	return hash, nil
}

// CloseTokenAccountsContext closes the given zero-balance token accounts in batches, returning
// the reclaimed rent to the wallet. When live is false the transaction is only simulated.
func (w *WalletClient) CloseTokenAccountsContext(ctx context.Context, accounts []TokenAccountInfo, live bool) (RentReclaimResult, error) {
	res := RentReclaimResult{Signatures: []string{}, Live: live}
	if ctx == nil {
		ctx = context.Background()
	}
	owner := w.PublicKey()
	if owner == "" {
		return res, errors.New("wallet public key tidak tersedia")
	}
	ownerBytes, err := base58Decode(owner)
	if err != nil || len(ownerBytes) != ed25519.PublicKeySize {
		return res, errors.New("wallet public key tidak valid")
	}

	pending := make([]TokenAccountInfo, 0, len(accounts))
	seen := map[string]bool{}
	for _, acc := range accounts {
		if acc.Amount != 0 || seen[acc.Account] {
			continue
		}
		if acc.ProgramID != TokenProgramID && acc.ProgramID != Token2022ProgramID {
			continue
		}
		if !isValidSolanaMint(acc.Account) {
			continue
		}
		seen[acc.Account] = true
		pending = append(pending, acc)
	}
	if len(pending) == 0 {
		return res, nil
	}

	batches := 0
	for start := 0; start < len(pending) && batches < maxRentSweepTxs; start += maxCloseAccountsPerTx {
		end := start + maxCloseAccountsPerTx
		if end > len(pending) {
			end = len(pending)
		}
		batch := pending[start:end]
		batches++
		if err := w.closeAccountsBatchContext(ctx, ed25519.PublicKey(ownerBytes), batch, live, &res); err != nil {
			res.FailedBatches++
			res.LastError = err.Error()
			// A single unclosable account (frozen / extension) must not block the rest.
			if len(batch) > 1 {
				for _, acc := range batch {
					if err := w.closeAccountsBatchContext(ctx, ed25519.PublicKey(ownerBytes), []TokenAccountInfo{acc}, live, &res); err != nil {
						res.LastError = err.Error()
					}
					batches++
					if batches >= maxRentSweepTxs {
						break
					}
				}
			}
		}
	}
	res.ReclaimedSOL = float64(res.ReclaimedLamports) / 1e9
	res.ReclaimedSOL = round6(res.ReclaimedSOL)
	return res, nil
}

func (w *WalletClient) closeAccountsBatchContext(ctx context.Context, owner ed25519.PublicKey, batch []TokenAccountInfo, live bool, res *RentReclaimResult) error {
	blockhash, err := w.latestBlockhashContext(ctx)
	if err != nil {
		return fmt.Errorf("blockhash: %w", err)
	}
	raw, err := buildCloseAccountsTx(owner, batch, blockhash)
	if err != nil {
		return err
	}
	signedB64, err := w.signCloseAccountsTx(raw)
	if err != nil {
		return err
	}
	ok, logs, simErr := w.SimulateTransactionContext(ctx, signedB64)
	if !ok || simErr != nil {
		if simErr != nil {
			return fmt.Errorf("simulasi close gagal: %w (%s)", simErr, logs)
		}
		return fmt.Errorf("simulasi close gagal (%s)", logs)
	}
	if !live {
		res.Simulated += len(batch)
		var lamports uint64
		for _, acc := range batch {
			lamports += acc.Lamports
		}
		res.ReclaimedLamports += lamports
		return nil
	}
	sig, err := w.SendTransactionContext(ctx, signedB64)
	if err != nil {
		return fmt.Errorf("kirim close: %w", err)
	}
	timeout := time.Duration(DefaultTxConfirmSec) * time.Second
	if w.cfg != nil && w.cfg.TxConfirmTimeoutSec > 0 {
		timeout = time.Duration(w.cfg.TxConfirmTimeoutSec) * time.Second
	}
	if err := w.ConfirmTransactionContext(ctx, sig, timeout); err != nil && !errors.Is(err, ErrTxConfirmTimeout) {
		return fmt.Errorf("konfirmasi close: %w", err)
	}
	res.Signatures = append(res.Signatures, sig)
	res.Closed += len(batch)
	for _, acc := range batch {
		res.ReclaimedLamports += acc.Lamports
	}
	return nil
}

// ReclaimRent closes every zero-balance token account of the wallet and reports the rent
// recovered. Requires a signer; when live execution is not armed the sweep only simulates.
func (c *Crew) ReclaimRent(ctx context.Context) (RentReclaimResult, error) {
	c.mu.RLock()
	wallet := c.wallet
	cfg := c.cfg
	c.mu.RUnlock()
	if wallet == nil || cfg == nil {
		return RentReclaimResult{}, errors.New("wallet client tidak tersedia")
	}
	if !wallet.HasSigner() {
		return RentReclaimResult{}, errors.New("SOLANA_PRIVATE_KEY tidak tersedia")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RentReclaimResult{}, err
	}
	pub := wallet.PublicKey()
	accounts, err := wallet.ListTokenAccountsContext(ctx, pub)
	if err != nil {
		return RentReclaimResult{}, fmt.Errorf("baca akun token: %w", err)
	}
	live := false
	if armed, _ := cfg.IsLiveExecutionArmed(); armed {
		live = true
	}
	res, err := wallet.CloseTokenAccountsContext(ctx, accounts, live)
	if res.Closed > 0 || res.Simulated > 0 {
		msg := fmt.Sprintf("KLAIM RENT: %d akun ditutup, %.6f SOL kembali", res.Closed, res.ReclaimedSOL)
		if !live {
			msg = fmt.Sprintf("KLAIM RENT (dryrun): %d akun bisa ditutup, %.6f SOL", res.Simulated, res.ReclaimedSOL)
		}
		c.mu.Lock()
		c.addLogLocked("Wallet", "INFO", msg)
		c.persistStateLocked()
		c.mu.Unlock()
		c.broadcastState()
	}
	if res.Closed > 0 {
		c.syncWalletBalanceContext(ctx)
	}
	return res, err
}

// autoCloseTokenAccountsForMint closes leftover zero-balance ATAs of a mint right after the bot
// fully exits a live position, so the rent is not stranded on the device wallet.
func (c *Crew) autoCloseTokenAccountsForMint(ctx context.Context, mint string) {
	mint = strings.TrimSpace(mint)
	if mint == "" {
		return
	}
	c.mu.RLock()
	wallet := c.wallet
	cfg := c.cfg
	c.mu.RUnlock()
	if wallet == nil || cfg == nil || !cfg.AutoCloseATA {
		return
	}
	if armed, _ := cfg.IsLiveExecutionArmed(); !armed {
		return
	}
	if !wallet.HasSigner() {
		return
	}
	pub := wallet.PublicKey()
	if pub == "" {
		return
	}
	accounts, err := wallet.ListTokenAccountsContext(ctx, pub)
	if err != nil {
		return
	}
	zero := make([]TokenAccountInfo, 0, 2)
	for _, acc := range accounts {
		if acc.Mint == mint && acc.Amount == 0 {
			zero = append(zero, acc)
		}
	}
	if len(zero) == 0 {
		return
	}
	res, err := wallet.CloseTokenAccountsContext(ctx, zero, true)
	if res.Closed == 0 {
		return
	}
	c.mu.Lock()
	c.addLogLocked("Wallet", "INFO", fmt.Sprintf("ATA %s ditutup, %.6f SOL rent kembali", shortMint(mint), res.ReclaimedSOL))
	c.persistStateLocked()
	c.mu.Unlock()
	c.broadcastState()
	if err == nil {
		c.syncWalletBalanceContext(ctx)
	}
}

func shortMint(mint string) string {
	if len(mint) <= 8 {
		return mint
	}
	return mint[:4] + "…" + mint[len(mint)-4:]
}
