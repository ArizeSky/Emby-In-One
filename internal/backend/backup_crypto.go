package backend

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
)

// Encrypted backup layout: magic, password salt, file salt, then AES-256-GCM
// chunks. The nonce is the chunk number plus a flag on the last chunk, so
// reordered, repeated and cut-off files are all refused. Every file gets its own
// key from its random salt, which keeps those counters unique.
const (
	backupMagic       = "EIOBAK1\n"
	backupSaltLen     = 16
	backupFileSaltLen = 32
	backupChunkLen    = 64 << 10
)

var (
	errBackupPassword      = errors.New("备份密码不正确，或备份文件已损坏")
	errBackupNeedsPassword = errors.New("该备份已加密，请输入创建时使用的备份密码")
	errBackupCorrupt       = errors.New("备份文件不完整或已损坏")
)

// backupKey is what the instance stores instead of the backup password.
type backupKey struct {
	Salt []byte `json:"salt"`
	Key  []byte `json:"key"`
}

func deriveBackupKey(password string, salt []byte) (*backupKey, error) {
	key, err := scryptKey([]byte(password), salt, 32768, 8, 1, 32)
	if err != nil {
		return nil, err
	}
	return &backupKey{Salt: salt, Key: key}, nil
}

func newBackupKey(password string) (*backupKey, error) {
	salt := make([]byte, backupSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	return deriveBackupKey(password, salt)
}

func (k *backupKey) aead(fileSalt []byte) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, k.Key, fileSalt, "emby-in-one backup v1", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func backupNonce(chunk uint64, last bool) []byte {
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint64(nonce[3:11], chunk)
	if last {
		nonce[11] = 1
	}
	return nonce
}

type backupEncrypter struct {
	w     io.Writer
	aead  cipher.AEAD
	buf   []byte
	chunk uint64
}

func newBackupEncrypter(w io.Writer, key *backupKey) (*backupEncrypter, error) {
	fileSalt := make([]byte, backupFileSaltLen)
	if _, err := rand.Read(fileSalt); err != nil {
		return nil, err
	}
	aead, err := key.aead(fileSalt)
	if err != nil {
		return nil, err
	}
	header := append(append([]byte(backupMagic), key.Salt...), fileSalt...)
	if _, err := w.Write(header); err != nil {
		return nil, err
	}
	return &backupEncrypter{w: w, aead: aead, buf: make([]byte, 0, backupChunkLen+aead.Overhead())}, nil
}

func (e *backupEncrypter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		// A full chunk is only sealed once more data follows: the last one
		// carries the end flag.
		if len(e.buf) == backupChunkLen {
			if err := e.seal(false); err != nil {
				return 0, err
			}
		}
		n := min(len(p), backupChunkLen-len(e.buf))
		e.buf = append(e.buf, p[:n]...)
		p = p[n:]
	}
	return total, nil
}

func (e *backupEncrypter) seal(last bool) error {
	_, err := e.w.Write(e.aead.Seal(e.buf[:0], backupNonce(e.chunk, last), e.buf, nil))
	e.chunk++
	e.buf = e.buf[:0]
	return err
}

// Close writes the last chunk; it does not close the underlying writer.
func (e *backupEncrypter) Close() error { return e.seal(true) }

type backupDecrypter struct {
	r     *bufio.Reader
	aead  cipher.AEAD
	buf   []byte
	plain []byte
	chunk uint64
	done  bool
}

func (d *backupDecrypter) Read(p []byte) (int, error) {
	for len(d.plain) == 0 {
		if d.done {
			return 0, io.EOF
		}
		n, err := io.ReadFull(d.r, d.buf)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return 0, err
		}
		if err == nil {
			if _, peekErr := d.r.Peek(1); peekErr != nil && !errors.Is(peekErr, io.EOF) {
				return 0, peekErr
			} else if peekErr != nil {
				d.done = true
			}
		} else {
			d.done = true
		}
		d.plain, err = d.aead.Open(d.buf[:0], backupNonce(d.chunk, d.done), d.buf[:n], nil)
		if err != nil {
			d.plain, d.done = nil, true
			if d.chunk == 0 {
				return 0, errBackupPassword
			}
			return 0, errBackupCorrupt
		}
		d.chunk++
	}
	n := copy(p, d.plain)
	d.plain = d.plain[n:]
	return n, nil
}

// openBackupStream returns the plain archive inside r. An encrypted file is
// opened with password or, when that is empty, with the stored key if it is the
// one the file was written with.
func openBackupStream(r io.Reader, password string, stored *backupKey) (plain io.Reader, encrypted bool, err error) {
	reader := bufio.NewReaderSize(r, backupChunkLen+64)
	head, err := reader.Peek(len(backupMagic))
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	if string(head) != backupMagic {
		return reader, false, nil
	}
	header := make([]byte, len(backupMagic)+backupSaltLen+backupFileSaltLen)
	if _, err := io.ReadFull(reader, header); err != nil {
		return nil, true, errBackupCorrupt
	}
	salt := header[len(backupMagic) : len(backupMagic)+backupSaltLen]
	key := stored
	switch {
	case password != "":
		if key, err = deriveBackupKey(password, salt); err != nil {
			return nil, true, err
		}
	case stored == nil || !bytes.Equal(stored.Salt, salt):
		return nil, true, errBackupNeedsPassword
	}
	aead, err := key.aead(header[len(backupMagic)+backupSaltLen:])
	if err != nil {
		return nil, true, err
	}
	return &backupDecrypter{r: reader, aead: aead, buf: make([]byte, backupChunkLen+aead.Overhead())}, true, nil
}
