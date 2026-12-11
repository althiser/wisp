// Package secrets encrypts small values (site environment variables, tokens,
// passwords) with AES-256-GCM under one 32-byte data key.
//
// The data key is generated once and stored in data/secrets.key wrapped by
// Windows DPAPI in the scope of the account NextServer runs as (never
// CRYPTPROTECT_LOCAL_MACHINE, which any local user could unwrap). The key
// file is created with a protected DACL granting only that account, SYSTEM
// and Administrators, and is put in place with an atomic rename so two
// processes starting at once agree on one key.
//
// Key file format (all integers little-endian):
//
//	0  "NXSK"           magic
//	4  uint8 version    = 1
//	5  uint8 wrapping   1 = DPAPI current user; 2 = passphrase (reserved for export/import)
//	6  uint16 reserved  = 0
//	8  uint32 n         payload length
//	12 payload[n]       wrapped key
//
// Ciphertext format: 0x01 (format version) | 12-byte nonce | GCM output. The
// version byte and the caller's associated data are authenticated, so a value
// copied to another slot (for example another site's variable) fails to
// decrypt when callers bind it with AAD such as "env/<siteID>/<key>".
//
// Exported surface:
//   - [LoadOrCreate] opens or creates the key file and returns a [Box].
//   - [NewBox] builds a Box from a raw key (tests, future passphrase import).
//   - [Box.Seal] and [Box.Open] encrypt and decrypt; [ErrDecrypt] reports a
//     wrong key or tampered ciphertext.
//   - [ErrKeyFile] wraps every unreadable or malformed key file failure.
//   - [KeyFileDACL] is the SDDL applied to the key file.
package secrets
