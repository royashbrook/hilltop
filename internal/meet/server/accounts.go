package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"net/http"
	"strings"
	"time"

	"github.com/marcus/hilltop/internal/cryptokit"
	"github.com/marcus/hilltop/internal/meet/proto"
)

const accountSchema = `
CREATE TABLE IF NOT EXISTS accounts(
  id TEXT PRIMARY KEY,
  username TEXT UNIQUE NOT NULL,
  salt BLOB NOT NULL,
  kdf TEXT NOT NULL,
  proof_hash TEXT NOT NULL,
  wrapped_vault_key BLOB NOT NULL,
  vault BLOB,
  vault_ver INTEGER NOT NULL DEFAULT 0,
  devices_rev INTEGER NOT NULL DEFAULT 0,
  email TEXT NOT NULL DEFAULT '',
  recovery_vault_key BLOB,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS devices(
  id TEXT PRIMARY KEY,
  account_id TEXT NOT NULL,
  token_hash TEXT NOT NULL,
  name BLOB,
  kind TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  last_seen_at INTEGER NOT NULL,
  revoked_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS devices_account ON devices(account_id);
CREATE TABLE IF NOT EXISTS pairings(
  id TEXT PRIMARY KEY,
  code_hash TEXT NOT NULL,
  account_id TEXT NOT NULL DEFAULT '',
  new_device_pub BLOB NOT NULL,
  sealed_payload BLOB,
  device_id TEXT NOT NULL DEFAULT '',
  device_token TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL DEFAULT '',
  note BLOB,
  state TEXT NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS pairings_expires ON pairings(expires_at);
CREATE TABLE IF NOT EXISTS email_codes(
  id TEXT PRIMARY KEY,
  purpose TEXT NOT NULL,
  account_id TEXT NOT NULL,
  email TEXT NOT NULL DEFAULT '',
  code_hash TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS email_codes_expires ON email_codes(expires_at);
CREATE INDEX IF NOT EXISTS email_codes_account ON email_codes(account_id, purpose);
`

// AccountStore covers account, device, vault, pairing and seat-ownership
// operations persisted inside the same SQLite database as chats.
type AccountStore interface {
	CreateAccount(r proto.CreateAccountRequest, now int64) (proto.AccountAuthResponse, error)
	LoginParams(username string) (proto.LoginParamsResponse, error)
	Login(r proto.LoginRequest, now int64) (proto.AccountAuthResponse, error)
	Devices(bearer string, now int64) (proto.DevicesResponse, error)
	SignOutDevice(bearer string, now int64) (accountID, deviceID string, devicesRev int64, chats []Change, err error)
	RemoveDevice(bearer, targetID string, r proto.RemoveDeviceRequest, now int64) (accountID string, devicesRev int64, chats []Change, err error)
	ChangePassword(bearer string, r proto.ChangePasswordRequest, now int64) error
	DeleteAccount(bearer string, r proto.DeleteAccountRequest, now int64) (accountID string, deviceIDs []string, chats []Change, err error)
	GetVault(bearer string, now int64) (proto.VaultResponse, error)
	PutVault(bearer string, r proto.PutVaultRequest, now int64) (accountID string, ver int64, err error)
	ClaimSeat(bearer, chat, seat string, sig []byte, now int64) (Change, error)
	RotateSeatCredential(chat, cred string, r proto.RotateCredentialRequest) (Change, error)
	CreatePairing(bearer string, r proto.CreatePairingRequest, now int64) (proto.CreatePairingResponse, error)
	RequestPairing(id string, r proto.PairingRequestBody, now int64) (accountID string, err error)
	PairingStatus(bearer, id string, now int64) (proto.PairingStatusResponse, error)
	ApprovePairing(bearer, id string, r proto.ApprovePairingRequest, now int64) (accountID string, res proto.ApprovePairingResponse, err error)
	FinishPairing(id, code string, now int64) (proto.FinishPairingResponse, error)
	WatchAccount(bearer string) (accountID, deviceID string, vaultVer, devicesRev int64, err error)
	CreateChatAs(r proto.CreateChat, bearer string, now int64) (Change, error)
	JoinAs(link string, r proto.JoinRequest, bearer string, now int64) (proto.JoinResponse, Change, error)
	EmailStore
}

type authedDevice struct {
	id         string
	accountID  string
	lastSeenAt int64
}

// migrateAccounts prepares legacy 4881e1d databases and adds new columns safely.
func migrateAccounts(db *sql.DB) error {
	// In 4881e1d, a table named "devices" held (set_id, id, out) for the removed
	// sets sigchain machinery. Rename it aside so the clean account devices table
	// can be created.
	hasSetID, err := hasColumn(db, "devices", "set_id")
	if err != nil {
		return err
	}
	hasAccountID, err := hasColumn(db, "devices", "account_id")
	if err != nil {
		return err
	}
	if hasSetID && !hasAccountID {
		if _, err := db.Exec(`DROP TABLE IF EXISTS legacy_set_devices; ALTER TABLE devices RENAME TO legacy_set_devices`); err != nil {
			return err
		}
	}
	if _, err := db.Exec(accountSchema); err != nil {
		return err
	}
	for _, stmt := range []string{
		`ALTER TABLE seats ADD COLUMN account_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE seats ADD COLUMN ver INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE links ADD COLUMN device_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE accounts ADD COLUMN email TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE accounts ADD COLUMN recovery_vault_key BLOB`,
	} {
		if _, err := db.Exec(stmt); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS accounts_email ON accounts(email) WHERE email<>''`); err != nil {
		return err
	}
	if _, err := db.Exec(`INSERT OR IGNORE INTO meta VALUES('fake_salt_key', ?)`, cryptokit.Token()); err != nil {
		return err
	}
	return nil
}

type rowQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

func hasColumn(q rowQuerier, table, col string) (bool, error) {
	rows, err := q.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == col {
			return true, nil
		}
	}
	return false, rows.Err()
}

// authDevice verifies a device bearer token ("<device_id>.<secret>", or with
// an optional trailing ".<seat_id>"). Wrong or unknown credentials return
// not_found; a valid secret for a revoked device returns device_removed.
func authDevice(tx *sql.Tx, bearer string) (authedDevice, error) {
	var d authedDevice
	_, deviceID, secret, _ := proto.ParseBearer(bearer)
	if deviceID == "" {
		return d, refuse(proto.ErrNotFound)
	}
	var tokenHash string
	var revokedAt int64
	err := tx.QueryRow(`SELECT id, account_id, token_hash, last_seen_at, revoked_at FROM devices WHERE id=?`, deviceID).
		Scan(&d.id, &d.accountID, &tokenHash, &d.lastSeenAt, &revokedAt)
	if err != nil || !cryptokit.EqualHash(tokenHash, cryptokit.Hash(secret)) {
		return d, refuse(proto.ErrNotFound)
	}
	if revokedAt != 0 {
		return d, refuse(proto.ErrDeviceRemoved)
	}
	return d, nil
}

func touchDevice(tx *sql.Tx, d authedDevice, now int64) {
	if now > 0 && now-d.lastSeenAt >= 60_000 {
		_, _ = tx.Exec(`UPDATE devices SET last_seen_at=? WHERE id=?`, now, d.id)
	}
}

func validPasswordFields(salt []byte, kdf, proof string, wrapped []byte) (string, bool) {
	if len(salt) != cryptokit.PasswordSaltSize {
		return "", false
	}
	p, err := cryptokit.ParseKDFParams(kdf)
	if err != nil {
		return "", false
	}
	if !proto.ValidID(proof, 32) {
		return "", false
	}
	if len(wrapped) == 0 || len(wrapped) > 4096 {
		return "", false
	}
	return p.Encode(), true
}

func validDeviceMeta(name []byte, kind string) bool {
	return len(name) <= DeviceNameBytes && len(kind) <= DeviceKindBytes
}

func activeDeviceCount(tx *sql.Tx, accountID string) (n int, err error) {
	err = tx.QueryRow(`SELECT COUNT(*) FROM devices WHERE account_id=? AND revoked_at=0`, accountID).Scan(&n)
	return
}

func (d *DB) CreateAccount(r proto.CreateAccountRequest, now int64) (res proto.AccountAuthResponse, err error) {
	kdf, ok := validPasswordFields(r.Salt, r.KDF, r.Proof, r.WrappedVaultKey)
	if !proto.ValidUsername(r.Username) ||
		!ok ||
		len(r.Vault) > VaultBytes ||
		!validDeviceMeta(r.DeviceName, r.DeviceKind) {
		return res, refuse(proto.ErrBadRequest)
	}
	accountID := cryptokit.ID()
	deviceID := cryptokit.ID()
	deviceSecret := cryptokit.Token()
	proofHash := cryptokit.Hash(r.Proof)
	var vaultVer int64
	if len(r.Vault) > 0 {
		vaultVer = 1
	}
	err = d.tx(func(tx *sql.Tx) error {
		var exists int
		if tx.QueryRow(`SELECT COUNT(*) FROM accounts WHERE username=?`, r.Username).Scan(&exists); exists > 0 {
			return refuse(proto.ErrUsernameTaken)
		}
		if _, err := tx.Exec(`INSERT INTO accounts(id,username,salt,kdf,proof_hash,wrapped_vault_key,vault,vault_ver,devices_rev,created_at) VALUES(?,?,?,?,?,?,?,?,1,?)`,
			accountID, r.Username, r.Salt, kdf, proofHash, r.WrappedVaultKey, nullableBytes(r.Vault), vaultVer, now); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO devices(id,account_id,token_hash,name,kind,created_at,last_seen_at,revoked_at) VALUES(?,?,?,?,?,?,?,0)`,
			deviceID, accountID, cryptokit.Hash(deviceSecret), nullableBytes(r.DeviceName), r.DeviceKind, now, now); err != nil {
			return err
		}
		res = proto.AccountAuthResponse{
			AccountID:       accountID,
			Username:        r.Username,
			DeviceID:        deviceID,
			DeviceToken:     proto.FormatDeviceToken(deviceID, deviceSecret),
			WrappedVaultKey: r.WrappedVaultKey,
			Vault:           r.Vault,
			VaultVer:        vaultVer,
			DevicesRev:      1,
		}
		return nil
	})
	return
}

func nullableBytes(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

func (d *DB) LoginParams(username string) (res proto.LoginParamsResponse, err error) {
	if !proto.ValidUsername(username) {
		return res, refuse(proto.ErrBadRequest)
	}
	err = d.tx(func(tx *sql.Tx) error {
		if tx.QueryRow(`SELECT salt, kdf FROM accounts WHERE username=?`, username).Scan(&res.Salt, &res.KDF) == nil {
			return nil
		}
		var key string
		if err := tx.QueryRow(`SELECT value FROM meta WHERE key='fake_salt_key'`).Scan(&key); err != nil {
			return err
		}
		sum := sha256.Sum256([]byte(key + "\n" + username))
		res.Salt = sum[:cryptokit.PasswordSaltSize]
		res.KDF = cryptokit.DefaultKDF.Encode()
		return nil
	})
	return
}

func (d *DB) Login(r proto.LoginRequest, now int64) (res proto.AccountAuthResponse, err error) {
	if !proto.ValidUsername(r.Username) || !proto.ValidID(r.Proof, 32) {
		return res, refuse(proto.ErrNoMatch)
	}
	if !validDeviceMeta(r.DeviceName, r.DeviceKind) {
		return res, refuse(proto.ErrBadRequest)
	}
	err = d.tx(func(tx *sql.Tx) error {
		var accountID, proofHash string
		var wrapped, vault []byte
		var vaultVer, devicesRev int64
		if tx.QueryRow(`SELECT id, proof_hash, wrapped_vault_key, vault, vault_ver, devices_rev FROM accounts WHERE username=?`, r.Username).
			Scan(&accountID, &proofHash, &wrapped, &vault, &vaultVer, &devicesRev) != nil {
			return refuse(proto.ErrNoMatch)
		}
		if !cryptokit.EqualHash(proofHash, cryptokit.Hash(r.Proof)) {
			return refuse(proto.ErrNoMatch)
		}
		n, err := activeDeviceCount(tx, accountID)
		if err != nil {
			return err
		}
		if n >= MaxDevicesPerAccount {
			return refuse(proto.ErrDevicesFull)
		}
		deviceID := cryptokit.ID()
		deviceSecret := cryptokit.Token()
		devicesRev++
		if _, err := tx.Exec(`INSERT INTO devices(id,account_id,token_hash,name,kind,created_at,last_seen_at,revoked_at) VALUES(?,?,?,?,?,?,?,0)`,
			deviceID, accountID, cryptokit.Hash(deviceSecret), nullableBytes(r.DeviceName), r.DeviceKind, now, now); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE accounts SET devices_rev=? WHERE id=?`, devicesRev, accountID); err != nil {
			return err
		}
		res = proto.AccountAuthResponse{
			AccountID:       accountID,
			Username:        r.Username,
			DeviceID:        deviceID,
			DeviceToken:     proto.FormatDeviceToken(deviceID, deviceSecret),
			WrappedVaultKey: wrapped,
			Vault:           vault,
			VaultVer:        vaultVer,
			DevicesRev:      devicesRev,
		}
		return nil
	})
	return
}

func (d *DB) Devices(bearer string, now int64) (res proto.DevicesResponse, err error) {
	res.Devices = []proto.DeviceInfo{}
	err = d.tx(func(tx *sql.Tx) error {
		dev, err := authDevice(tx, bearer)
		if err != nil {
			return err
		}
		touchDevice(tx, dev, now)
		if err := tx.QueryRow(`SELECT devices_rev FROM accounts WHERE id=?`, dev.accountID).Scan(&res.DevicesRev); err != nil {
			return err
		}
		rows, err := tx.Query(`SELECT id, name, kind, created_at, last_seen_at FROM devices WHERE account_id=? AND revoked_at=0 ORDER BY created_at, id`, dev.accountID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var info proto.DeviceInfo
			if err := rows.Scan(&info.ID, &info.Name, &info.Kind, &info.CreatedAt, &info.LastSeenAt); err != nil {
				return err
			}
			info.Current = info.ID == dev.id
			res.Devices = append(res.Devices, info)
		}
		return rows.Err()
	})
	return
}

// revokeDeviceTx marks targetID revoked, closes open links it created, and
// bumps chats.rev for each affected chat and accounts.devices_rev.
func revokeDeviceTx(tx *sql.Tx, accountID, targetID string, now int64) (devicesRev int64, chats []Change, err error) {
	res, err := tx.Exec(`UPDATE devices SET revoked_at=? WHERE id=? AND account_id=? AND revoked_at=0`, now, targetID, accountID)
	if err != nil {
		return 0, nil, err
	}
	changed, _ := res.RowsAffected()
	if changed == 0 {
		// Distinguish unknown device from already-revoked device in this account.
		var revokedAt int64
		if tx.QueryRow(`SELECT revoked_at FROM devices WHERE id=? AND account_id=?`, targetID, accountID).Scan(&revokedAt) != nil {
			return 0, nil, refuse(proto.ErrNotFound)
		}
		err = tx.QueryRow(`SELECT devices_rev FROM accounts WHERE id=?`, accountID).Scan(&devicesRev)
		return devicesRev, nil, err
	}
	if err := tx.QueryRow(`UPDATE accounts SET devices_rev=devices_rev+1 WHERE id=? RETURNING devices_rev`, accountID).Scan(&devicesRev); err != nil {
		return 0, nil, err
	}
	for _, t := range []string{"chat_push", "device_push", "read_marks"} {
		if _, err := tx.Exec(`DELETE FROM `+t+` WHERE device_id=?`, targetID); err != nil {
			return 0, nil, err
		}
	}
	rows, err := tx.Query(`SELECT DISTINCT chat FROM links WHERE device_id=? AND state='open'`, targetID)
	if err != nil {
		return 0, nil, err
	}
	var affected []string
	for rows.Next() {
		var chat string
		if err := rows.Scan(&chat); err != nil {
			rows.Close()
			return 0, nil, err
		}
		affected = append(affected, chat)
	}
	if err := rows.Close(); err != nil {
		return 0, nil, err
	}
	if _, err := tx.Exec(`UPDATE links SET state='revoked', note=NULL WHERE device_id=? AND state='open'`, targetID); err != nil {
		return 0, nil, err
	}
	for _, chat := range affected {
		if _, err := tx.Exec(`UPDATE chats SET rev=rev+1 WHERE id=?`, chat); err != nil {
			return 0, nil, err
		}
		chats = append(chats, heads(tx, chat))
	}
	return devicesRev, chats, nil
}

func (d *DB) SignOutDevice(bearer string, now int64) (accountID, deviceID string, devicesRev int64, chats []Change, err error) {
	err = d.tx(func(tx *sql.Tx) error {
		dev, err := authDevice(tx, bearer)
		if err != nil {
			return err
		}
		accountID, deviceID = dev.accountID, dev.id
		devicesRev, chats, err = revokeDeviceTx(tx, dev.accountID, dev.id, now)
		return err
	})
	return
}

func (d *DB) RemoveDevice(bearer, targetID string, r proto.RemoveDeviceRequest, now int64) (accountID string, devicesRev int64, chats []Change, err error) {
	if !proto.ValidID(targetID, 16) {
		return "", 0, nil, refuse(proto.ErrNotFound)
	}
	var newKDF string
	if r.NewPassword != nil {
		var ok bool
		newKDF, ok = validPasswordFields(r.NewPassword.Salt, r.NewPassword.KDF, r.NewPassword.Proof, r.NewPassword.WrappedVaultKey)
		if !ok {
			return "", 0, nil, refuse(proto.ErrBadRequest)
		}
	}
	err = d.tx(func(tx *sql.Tx) error {
		dev, err := authDevice(tx, bearer)
		if err != nil {
			return err
		}
		if targetID == dev.id {
			return refuse(proto.ErrBadRequest)
		}
		touchDevice(tx, dev, now)
		var proofHash string
		if err := tx.QueryRow(`SELECT proof_hash FROM accounts WHERE id=?`, dev.accountID).Scan(&proofHash); err != nil {
			return err
		}
		if !proto.ValidID(r.Proof, 32) || !cryptokit.EqualHash(proofHash, cryptokit.Hash(r.Proof)) {
			return refuse(proto.ErrNoMatch)
		}
		accountID = dev.accountID
		devicesRev, chats, err = revokeDeviceTx(tx, dev.accountID, targetID, now)
		if err != nil {
			return err
		}
		if r.NewPassword != nil {
			np := r.NewPassword
			if _, err := tx.Exec(`UPDATE accounts SET salt=?, kdf=?, proof_hash=?, wrapped_vault_key=? WHERE id=?`,
				np.Salt, newKDF, cryptokit.Hash(np.Proof), np.WrappedVaultKey, dev.accountID); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM email_codes WHERE account_id=? AND purpose IN ('reset_code','reset_token')`, dev.accountID); err != nil {
				return err
			}
		}
		return nil
	})
	return
}

func (d *DB) ChangePassword(bearer string, r proto.ChangePasswordRequest, now int64) error {
	newKDF, ok := validPasswordFields(r.Salt, r.KDF, r.NewProof, r.WrappedVaultKey)
	if !ok {
		return refuse(proto.ErrBadRequest)
	}
	return d.tx(func(tx *sql.Tx) error {
		dev, err := authDevice(tx, bearer)
		if err != nil {
			return err
		}
		touchDevice(tx, dev, now)
		var proofHash string
		if err := tx.QueryRow(`SELECT proof_hash FROM accounts WHERE id=?`, dev.accountID).Scan(&proofHash); err != nil {
			return err
		}
		if !proto.ValidID(r.Proof, 32) || !cryptokit.EqualHash(proofHash, cryptokit.Hash(r.Proof)) {
			return refuse(proto.ErrNoMatch)
		}
		if _, err = tx.Exec(`UPDATE accounts SET salt=?, kdf=?, proof_hash=?, wrapped_vault_key=? WHERE id=?`,
			r.Salt, newKDF, cryptokit.Hash(r.NewProof), r.WrappedVaultKey, dev.accountID); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM email_codes WHERE account_id=? AND purpose IN ('reset_code','reset_token')`, dev.accountID)
		return err
	})
}

func (d *DB) DeleteAccount(bearer string, r proto.DeleteAccountRequest, now int64) (accountID string, deviceIDs []string, chats []Change, err error) {
	err = d.tx(func(tx *sql.Tx) error {
		dev, err := authDevice(tx, bearer)
		if err != nil {
			return err
		}
		var proofHash string
		if err := tx.QueryRow(`SELECT proof_hash FROM accounts WHERE id=?`, dev.accountID).Scan(&proofHash); err != nil {
			return err
		}
		if !proto.ValidID(r.Proof, 32) || !cryptokit.EqualHash(proofHash, cryptokit.Hash(r.Proof)) {
			return refuse(proto.ErrNoMatch)
		}
		rows, err := tx.Query(`SELECT id FROM devices WHERE account_id=?`, dev.accountID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			deviceIDs = append(deviceIDs, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		var affected []string
		if len(deviceIDs) > 0 {
			placeholders := strings.Repeat("?,", len(deviceIDs)-1) + "?"
			args := make([]any, len(deviceIDs))
			for i, id := range deviceIDs {
				args[i] = id
			}
			lrows, err := tx.Query(`SELECT DISTINCT chat FROM links WHERE device_id IN (`+placeholders+`) AND state='open'`, args...)
			if err != nil {
				return err
			}
			for lrows.Next() {
				var chat string
				if err := lrows.Scan(&chat); err != nil {
					lrows.Close()
					return err
				}
				affected = append(affected, chat)
			}
			if err := lrows.Close(); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE links SET state='revoked', note=NULL WHERE device_id IN (`+placeholders+`) AND state='open'`, args...); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`UPDATE seats SET account_id='', cred_hash='deleted:' || id, ver=ver+1 WHERE account_id=?`, dev.accountID); err != nil {
			return err
		}
		for _, chat := range affected {
			if _, err := tx.Exec(`UPDATE chats SET rev=rev+1 WHERE id=?`, chat); err != nil {
				return err
			}
			chats = append(chats, heads(tx, chat))
		}
		for _, q := range []string{
			`DELETE FROM email_codes WHERE account_id=?`,
			`DELETE FROM pairings WHERE account_id=?`,
			`DELETE FROM chat_push WHERE device_id IN (SELECT id FROM devices WHERE account_id=?)`,
			`DELETE FROM device_push WHERE account_id=?`,
			`DELETE FROM read_marks WHERE account_id=?`,
			`DELETE FROM devices WHERE account_id=?`,
			`DELETE FROM accounts WHERE id=?`,
		} {
			if _, err := tx.Exec(q, dev.accountID); err != nil {
				return err
			}
		}
		accountID = dev.accountID
		return nil
	})
	return
}

func (d *DB) GetVault(bearer string, now int64) (res proto.VaultResponse, err error) {
	err = d.tx(func(tx *sql.Tx) error {
		dev, err := authDevice(tx, bearer)
		if err != nil {
			return err
		}
		touchDevice(tx, dev, now)
		return tx.QueryRow(`SELECT vault, vault_ver FROM accounts WHERE id=?`, dev.accountID).Scan(&res.Vault, &res.VaultVer)
	})
	return
}

func (d *DB) PutVault(bearer string, r proto.PutVaultRequest, now int64) (accountID string, ver int64, err error) {
	if len(r.Vault) == 0 {
		return "", 0, refuse(proto.ErrBadRequest)
	}
	if len(r.Vault) > VaultBytes {
		return "", 0, refuse(proto.ErrTooLarge)
	}
	err = d.tx(func(tx *sql.Tx) error {
		dev, err := authDevice(tx, bearer)
		if err != nil {
			return err
		}
		touchDevice(tx, dev, now)
		var current int64
		if err := tx.QueryRow(`SELECT vault_ver FROM accounts WHERE id=?`, dev.accountID).Scan(&current); err != nil {
			return err
		}
		if r.On != nil && *r.On != current {
			return refuse(proto.ErrStale)
		}
		ver = current + 1
		if _, err := tx.Exec(`UPDATE accounts SET vault=?, vault_ver=? WHERE id=?`, r.Vault, ver, dev.accountID); err != nil {
			return err
		}
		accountID = dev.accountID
		return nil
	})
	return
}

func (d *DB) ClaimSeat(bearer, chat, seatID string, sig []byte, now int64) (c Change, err error) {
	if !proto.ValidID(chat, 16) || !proto.ValidID(seatID, 32) {
		return c, refuse(proto.ErrBadRequest)
	}
	err = d.tx(func(tx *sql.Tx) error {
		dev, err := authDevice(tx, bearer)
		if err != nil {
			return err
		}
		touchDevice(tx, dev, now)
		// Verify signature before reading seat state so an invalid signature
		// reveals nothing about whether the seat exists or its status.
		if !proto.ClaimSigned(sig, chat, seatID, dev.accountID) {
			return refuse(proto.ErrBadRequest)
		}
		var state, accountID, oldHash string
		if tx.QueryRow(`SELECT state, account_id, cred_hash FROM seats WHERE chat=? AND id=?`, chat, seatID).Scan(&state, &accountID, &oldHash) != nil {
			return refuse(proto.ErrNotFound)
		}
		if state != "in" {
			return refuse(state)
		}
		if accountID == dev.accountID {
			c = heads(tx, chat)
			return nil
		}
		if accountID != "" {
			return refuse(proto.ErrForbidden)
		}
		if _, err := tx.Exec(`UPDATE seats SET account_id=?, ver=ver+1 WHERE chat=? AND id=?`, dev.accountID, chat, seatID); err != nil {
			return err
		}
		// Its devices each set their own address from now on.
		if _, err := tx.Exec(`DELETE FROM chat_push WHERE chat=? AND seat=? AND device_id=''`, chat, seatID); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE chats SET rev=rev+1 WHERE id=?`, chat); err != nil {
			return err
		}
		c = heads(tx, chat)
		c.RotatedCred = oldHash
		c.RotatedSeat = seatID
		c.RotatedByDevice = dev.id
		return nil
	})
	return
}

func (d *DB) RotateSeatCredential(chat, cred string, r proto.RotateCredentialRequest) (c Change, err error) {
	if !proto.ValidID(r.CredentialHash, 32) {
		return c, refuse(proto.ErrBadRequest)
	}
	err = d.tx(func(tx *sql.Tx) error {
		s, err := member(tx, chat, cred)
		if err != nil {
			return err
		}
		if !proto.RotateCredSigned(r.Sig, chat, s.id, r.CredentialHash) {
			return refuse(proto.ErrBadRequest)
		}
		var oldHash string
		if err := tx.QueryRow(`SELECT cred_hash FROM seats WHERE chat=? AND id=?`, chat, s.id).Scan(&oldHash); err != nil {
			return err
		}
		if oldHash == r.CredentialHash {
			return nil
		}
		var conflict int
		if tx.QueryRow(`SELECT COUNT(*) FROM seats WHERE chat=? AND cred_hash=? AND id<>?`, chat, r.CredentialHash, s.id).Scan(&conflict); conflict > 0 {
			return refuse(proto.ErrConflict)
		}
		if _, err := tx.Exec(`UPDATE seats SET cred_hash=? WHERE chat=? AND id=?`, r.CredentialHash, chat, s.id); err != nil {
			return err
		}
		// The address under the old credential may be a removed device's.
		// Whoever has the new one sets theirs again.
		if _, err := tx.Exec(`DELETE FROM chat_push WHERE chat=? AND seat=? AND device_id=''`, chat, s.id); err != nil {
			return err
		}
		c = heads(tx, chat)
		c.RotatedCred = oldHash
		c.RotatedSeat = s.id
		c.RotatedByDevice = s.deviceID
		return nil
	})
	return
}

func (d *DB) CreatePairing(bearer string, r proto.CreatePairingRequest, now int64) (res proto.CreatePairingResponse, err error) {
	if !proto.ValidID(r.ID, 16) || !proto.ValidID(r.CodeHash, 32) {
		return res, refuse(proto.ErrBadRequest)
	}
	expires := now + PairingLife.Milliseconds()
	err = d.tx(func(tx *sql.Tx) error {
		dev, err := authDevice(tx, bearer)
		if err != nil {
			return err
		}
		touchDevice(tx, dev, now)
		if _, err := tx.Exec(`DELETE FROM pairings WHERE expires_at<=?`, now); err != nil {
			return err
		}
		var exists int
		if tx.QueryRow(`SELECT COUNT(*) FROM pairings WHERE id=?`, r.ID).Scan(&exists); exists > 0 {
			return refuse(proto.ErrConflict)
		}
		if _, err := tx.Exec(`INSERT INTO pairings(id,code_hash,account_id,new_device_pub,state,expires_at) VALUES(?,?,?,X'',?,?)`,
			r.ID, r.CodeHash, dev.accountID, proto.PairingWaiting, expires); err != nil {
			return err
		}
		res = proto.CreatePairingResponse{ID: r.ID, ExpiresAt: expires}
		return nil
	})
	return
}

func (d *DB) RequestPairing(id string, r proto.PairingRequestBody, now int64) (accountID string, err error) {
	if !proto.ValidID(id, 16) || !proto.ValidID(r.Code, 32) {
		return "", refuse(proto.ErrNotFound)
	}
	if len(r.Pub) != 32 || len(r.Kind) > DeviceKindBytes || len(r.Note) > PairingNoteBytes {
		return "", refuse(proto.ErrBadRequest)
	}
	codeHash := cryptokit.Hash(r.Code)
	expired := false
	err = d.tx(func(tx *sql.Tx) error {
		var storedHash, state string
		var expires int64
		if tx.QueryRow(`SELECT code_hash, account_id, state, expires_at FROM pairings WHERE id=?`, id).
			Scan(&storedHash, &accountID, &state, &expires) != nil || !cryptokit.EqualHash(storedHash, codeHash) {
			return refuse(proto.ErrNotFound)
		}
		if now >= expires {
			expired = true
			_, err := tx.Exec(`DELETE FROM pairings WHERE id=?`, id)
			return err
		}
		if state != proto.PairingWaiting {
			return refuse(proto.ErrPairingUsed)
		}
		_, err := tx.Exec(`UPDATE pairings SET new_device_pub=?, kind=?, note=?, state=? WHERE id=?`,
			r.Pub, r.Kind, nullableBytes(r.Note), proto.PairingRequested, id)
		return err
	})
	if err == nil && expired {
		return "", refuse(proto.ErrPairingExpired)
	}
	return
}

func (d *DB) PairingStatus(bearer, id string, now int64) (res proto.PairingStatusResponse, err error) {
	if !proto.ValidID(id, 16) {
		return res, refuse(proto.ErrNotFound)
	}
	expired := false
	err = d.tx(func(tx *sql.Tx) error {
		dev, err := authDevice(tx, bearer)
		if err != nil {
			return err
		}
		touchDevice(tx, dev, now)
		var accountID string
		var pub []byte
		if tx.QueryRow(`SELECT account_id, state, expires_at, new_device_pub, kind, note, device_id FROM pairings WHERE id=?`, id).
			Scan(&accountID, &res.State, &res.ExpiresAt, &pub, &res.Kind, &res.Note, &res.DeviceID) != nil || accountID != dev.accountID {
			return refuse(proto.ErrNotFound)
		}
		if now >= res.ExpiresAt {
			expired = true
			_, err := tx.Exec(`DELETE FROM pairings WHERE id=?`, id)
			return err
		}
		res.ID = id
		if len(pub) > 0 {
			res.Pub = pub
		}
		return nil
	})
	if err == nil && expired {
		return proto.PairingStatusResponse{}, refuse(proto.ErrPairingExpired)
	}
	return
}

func (d *DB) ApprovePairing(bearer, id string, r proto.ApprovePairingRequest, now int64) (accountID string, res proto.ApprovePairingResponse, err error) {
	if !proto.ValidID(id, 16) {
		return "", res, refuse(proto.ErrNotFound)
	}
	if len(r.SealedPayload) == 0 || len(r.SealedPayload) > 64<<10 || !validDeviceMeta(r.DeviceName, r.DeviceKind) {
		return "", res, refuse(proto.ErrBadRequest)
	}
	expired := false
	err = d.tx(func(tx *sql.Tx) error {
		dev, err := authDevice(tx, bearer)
		if err != nil {
			return err
		}
		touchDevice(tx, dev, now)
		var state, kind string
		var expires int64
		if tx.QueryRow(`SELECT account_id, state, expires_at, kind FROM pairings WHERE id=?`, id).
			Scan(&accountID, &state, &expires, &kind) != nil || accountID != dev.accountID {
			return refuse(proto.ErrNotFound)
		}
		if now >= expires {
			expired = true
			_, err := tx.Exec(`DELETE FROM pairings WHERE id=?`, id)
			return err
		}
		if state != proto.PairingRequested {
			return refuse(proto.ErrPairingUsed)
		}
		n, err := activeDeviceCount(tx, dev.accountID)
		if err != nil {
			return err
		}
		if n >= MaxDevicesPerAccount {
			return refuse(proto.ErrDevicesFull)
		}
		if r.DeviceKind != "" {
			kind = r.DeviceKind
		}
		deviceID := cryptokit.ID()
		deviceSecret := cryptokit.Token()
		deviceToken := proto.FormatDeviceToken(deviceID, deviceSecret)
		if _, err := tx.Exec(`INSERT INTO devices(id,account_id,token_hash,name,kind,created_at,last_seen_at,revoked_at) VALUES(?,?,?,?,?,?,?,0)`,
			deviceID, dev.accountID, cryptokit.Hash(deviceSecret), nullableBytes(r.DeviceName), kind, now, now); err != nil {
			return err
		}
		var devicesRev int64
		if err := tx.QueryRow(`UPDATE accounts SET devices_rev=devices_rev+1 WHERE id=? RETURNING devices_rev`, dev.accountID).Scan(&devicesRev); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE pairings SET sealed_payload=?, device_id=?, device_token=?, state=? WHERE id=?`,
			r.SealedPayload, deviceID, deviceToken, proto.PairingApproved, id); err != nil {
			return err
		}
		res = proto.ApprovePairingResponse{DeviceID: deviceID, DevicesRev: devicesRev}
		return nil
	})
	if err == nil && expired {
		return "", proto.ApprovePairingResponse{}, refuse(proto.ErrPairingExpired)
	}
	return
}

func (d *DB) FinishPairing(id, code string, now int64) (res proto.FinishPairingResponse, err error) {
	if !proto.ValidID(id, 16) || !proto.ValidID(code, 32) {
		return res, refuse(proto.ErrNotFound)
	}
	codeHash := cryptokit.Hash(code)
	expired := false
	err = d.tx(func(tx *sql.Tx) error {
		var storedHash, state string
		var expires int64
		if tx.QueryRow(`SELECT code_hash, account_id, sealed_payload, device_id, device_token, state, expires_at FROM pairings WHERE id=?`, id).
			Scan(&storedHash, &res.AccountID, &res.SealedPayload, &res.DeviceID, &res.DeviceToken, &state, &expires) != nil ||
			!cryptokit.EqualHash(storedHash, codeHash) {
			return refuse(proto.ErrNotFound)
		}
		if now >= expires {
			expired = true
			_, err := tx.Exec(`DELETE FROM pairings WHERE id=?`, id)
			return err
		}
		if state != proto.PairingApproved {
			return refuse(proto.ErrForbidden)
		}
		if err := tx.QueryRow(`SELECT username, vault, vault_ver, devices_rev FROM accounts WHERE id=?`, res.AccountID).
			Scan(&res.Username, &res.Vault, &res.VaultVer, &res.DevicesRev); err != nil {
			return err
		}
		// One-time pickup: delete immediately in the same transaction.
		_, err := tx.Exec(`DELETE FROM pairings WHERE id=?`, id)
		return err
	})
	if err == nil && expired {
		return proto.FinishPairingResponse{}, refuse(proto.ErrPairingExpired)
	}
	return
}

func (d *DB) WatchAccount(bearer string) (accountID, deviceID string, vaultVer, devicesRev int64, err error) {
	err = d.tx(func(tx *sql.Tx) error {
		dev, err := authDevice(tx, bearer)
		if err != nil {
			return err
		}
		accountID, deviceID = dev.accountID, dev.id
		return tx.QueryRow(`SELECT vault_ver, devices_rev FROM accounts WHERE id=?`, dev.accountID).Scan(&vaultVer, &devicesRev)
	})
	return
}

func (d *DB) CreateChatAs(r proto.CreateChat, bearer string, now int64) (c Change, err error) {
	return d.createChat(r, bearer, now)
}

func (d *DB) JoinAs(link string, r proto.JoinRequest, bearer string, now int64) (proto.JoinResponse, Change, error) {
	return d.join(link, r, bearer, now)
}

// --- HTTP handlers for accounts, devices, vault, pairing, claim & rotate ---

func (s *Server) createAccount(w http.ResponseWriter, r *http.Request) {
	if s.Closed && r.Context().Value(signupDoor{}) == nil {
		s.reply(w, nil, refuse(proto.ErrForbidden))
		return
	}
	var req proto.CreateAccountRequest
	if err := s.read(w, r, AccountRequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	if s.over(r, "accounts", NewAccountsPerHour, time.Hour, true) {
		s.reply(w, nil, refuse(proto.ErrLimited))
		return
	}
	res, err := s.Store.CreateAccount(req, s.now())
	s.reply(w, res, err)
}

type signupDoor struct{}

// SignupHandler is Handler for a second listener that only the operator can
// reach. On a closed server it is the one place an account can be created.
func (s *Server) SignupHandler() http.Handler {
	h := s.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), signupDoor{}, true)))
	})
}

func (s *Server) loginParams(w http.ResponseWriter, r *http.Request) {
	res, err := s.Store.LoginParams(r.URL.Query().Get("username"))
	s.reply(w, res, err)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var req proto.LoginRequest
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	if s.over(r, "login-ip", FailedLoginsPerTenMinutes, 10*time.Minute, false) {
		s.reply(w, nil, refuse(proto.ErrLimited))
		return
	}
	if proto.ValidUsername(req.Username) && s.overKey("login-user "+req.Username, FailedLoginsPerUserPerTenMinutes, 10*time.Minute, false) {
		s.reply(w, nil, refuse(proto.ErrLimited))
		return
	}
	res, err := s.Store.Login(req, s.now())
	if isCode(err, proto.ErrNoMatch) {
		s.over(r, "login-ip", FailedLoginsPerTenMinutes, 10*time.Minute, true)
		if proto.ValidUsername(req.Username) {
			s.overKey("login-user "+req.Username, FailedLoginsPerUserPerTenMinutes, 10*time.Minute, true)
		}
	}
	s.reply(w, res, err)
	if err == nil {
		s.hub.notifyAccount(res.AccountID, proto.AccountChange{DevicesRev: res.DevicesRev})
	}
}

func (s *Server) listDevices(w http.ResponseWriter, r *http.Request) {
	res, err := s.Store.Devices(credential(r), s.now())
	s.reply(w, res, err)
}

func (s *Server) signOutDevice(w http.ResponseWriter, r *http.Request) {
	accountID, deviceID, devicesRev, chats, err := s.Store.SignOutDevice(credential(r), s.now())
	if err == nil {
		s.hub.revokeDevice(accountID, deviceID)
		s.transfers.abortDevice(deviceID)
		for _, c := range chats {
			s.hub.notify(c)
		}
		s.hub.notifyAccount(accountID, proto.AccountChange{DevicesRev: devicesRev})
	}
	s.reply(w, proto.RemoveDeviceResponse{DevicesRev: devicesRev}, err)
}

func (s *Server) removeDevice(w http.ResponseWriter, r *http.Request) {
	var req proto.RemoveDeviceRequest
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	bearer := credential(r)
	_, deviceID, _, _ := proto.ParseBearer(bearer)
	if deviceID == "" {
		s.reply(w, nil, refuse(proto.ErrNotFound))
		return
	}
	// Separate rate-limit bucket keyed by the signed-in device ID, so an
	// attacker exhausting IP/username limits cannot lock the owner out.
	if s.overKey("pw-device "+deviceID, FailedPasswordPerDevicePerTenMinutes, 10*time.Minute, false) {
		s.reply(w, nil, refuse(proto.ErrLimited))
		return
	}
	targetID := r.PathValue("id")
	accountID, devicesRev, chats, err := s.Store.RemoveDevice(bearer, targetID, req, s.now())
	if isCode(err, proto.ErrNoMatch) {
		s.overKey("pw-device "+deviceID, FailedPasswordPerDevicePerTenMinutes, 10*time.Minute, true)
	}
	if err == nil {
		// Cut off the removed device's streams and in-flight transfers before answering.
		s.hub.revokeDevice(accountID, targetID)
		s.transfers.abortDevice(targetID)
		for _, c := range chats {
			s.hub.notify(c)
		}
		s.hub.notifyAccount(accountID, proto.AccountChange{DevicesRev: devicesRev})
	}
	s.reply(w, proto.RemoveDeviceResponse{DevicesRev: devicesRev}, err)
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	var req proto.ChangePasswordRequest
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	bearer := credential(r)
	_, deviceID, _, _ := proto.ParseBearer(bearer)
	if deviceID == "" {
		s.reply(w, nil, refuse(proto.ErrNotFound))
		return
	}
	if s.overKey("pw-device "+deviceID, FailedPasswordPerDevicePerTenMinutes, 10*time.Minute, false) {
		s.reply(w, nil, refuse(proto.ErrLimited))
		return
	}
	err := s.Store.ChangePassword(bearer, req, s.now())
	if isCode(err, proto.ErrNoMatch) {
		s.overKey("pw-device "+deviceID, FailedPasswordPerDevicePerTenMinutes, 10*time.Minute, true)
	}
	s.reply(w, struct{}{}, err)
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	var req proto.DeleteAccountRequest
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	bearer := credential(r)
	_, deviceID, _, _ := proto.ParseBearer(bearer)
	if deviceID == "" {
		s.reply(w, nil, refuse(proto.ErrNotFound))
		return
	}
	if s.overKey("pw-device "+deviceID, FailedPasswordPerDevicePerTenMinutes, 10*time.Minute, false) {
		s.reply(w, nil, refuse(proto.ErrLimited))
		return
	}
	accountID, deviceIDs, chats, err := s.Store.DeleteAccount(bearer, req, s.now())
	if isCode(err, proto.ErrNoMatch) {
		s.overKey("pw-device "+deviceID, FailedPasswordPerDevicePerTenMinutes, 10*time.Minute, true)
	}
	if err == nil {
		for _, id := range deviceIDs {
			s.hub.revokeDevice(accountID, id)
			s.transfers.abortDevice(id)
		}
		for _, c := range chats {
			s.hub.notify(c)
		}
	}
	s.reply(w, struct{}{}, err)
}

func (s *Server) getVault(w http.ResponseWriter, r *http.Request) {
	res, err := s.Store.GetVault(credential(r), s.now())
	s.reply(w, res, err)
}

func (s *Server) putVault(w http.ResponseWriter, r *http.Request) {
	var req proto.PutVaultRequest
	if err := s.read(w, r, AccountRequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	accountID, ver, err := s.Store.PutVault(credential(r), req, s.now())
	s.reply(w, proto.PutVaultResponse{VaultVer: ver}, err)
	if err == nil {
		s.hub.notifyAccount(accountID, proto.AccountChange{VaultVer: ver})
	}
}

func (s *Server) claimSeat(w http.ResponseWriter, r *http.Request) {
	var req proto.ClaimSeatRequest
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	c, err := s.Store.ClaimSeat(credential(r), r.PathValue("chat"), r.PathValue("seat"), req.Sig, s.now())
	// Close streams using the old single-device credential before answering.
	s.hub.notify(c)
	s.reply(w, struct{}{}, err)
}

func (s *Server) rotateSeatCredential(w http.ResponseWriter, r *http.Request) {
	var req proto.RotateCredentialRequest
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	c, err := s.Store.RotateSeatCredential(r.PathValue("chat"), credential(r), req)
	// Close streams using the old credential before answering.
	s.hub.notify(c)
	s.reply(w, struct{}{}, err)
}

func (s *Server) createPairing(w http.ResponseWriter, r *http.Request) {
	var req proto.CreatePairingRequest
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	res, err := s.Store.CreatePairing(credential(r), req, s.now())
	s.reply(w, res, err)
}

func (s *Server) requestPairing(w http.ResponseWriter, r *http.Request) {
	var req proto.PairingRequestBody
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	if s.over(r, "pairings", FailedLinksPerTenMinutes, 10*time.Minute, false) {
		s.reply(w, nil, refuse(proto.ErrLimited))
		return
	}
	id := r.PathValue("id")
	accountID, err := s.Store.RequestPairing(id, req, s.now())
	if isCode(err, proto.ErrNotFound) {
		s.over(r, "pairings", FailedLinksPerTenMinutes, 10*time.Minute, true)
	}
	s.reply(w, struct{}{}, err)
	if err == nil {
		s.hub.notifyAccount(accountID, proto.AccountChange{Pairing: id})
	}
}

func (s *Server) pairingStatus(w http.ResponseWriter, r *http.Request) {
	res, err := s.Store.PairingStatus(credential(r), r.PathValue("id"), s.now())
	s.reply(w, res, err)
}

func (s *Server) approvePairing(w http.ResponseWriter, r *http.Request) {
	var req proto.ApprovePairingRequest
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	accountID, res, err := s.Store.ApprovePairing(credential(r), r.PathValue("id"), req, s.now())
	s.reply(w, res, err)
	if err == nil {
		s.hub.notifyAccount(accountID, proto.AccountChange{DevicesRev: res.DevicesRev})
	}
}

func (s *Server) finishPairing(w http.ResponseWriter, r *http.Request) {
	var req proto.FinishPairingRequest
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	if s.over(r, "pairings", FailedLinksPerTenMinutes, 10*time.Minute, false) {
		s.reply(w, nil, refuse(proto.ErrLimited))
		return
	}
	res, err := s.Store.FinishPairing(r.PathValue("id"), req.Code, s.now())
	if isCode(err, proto.ErrNotFound) {
		s.over(r, "pairings", FailedLinksPerTenMinutes, 10*time.Minute, true)
	}
	s.reply(w, res, err)
}
