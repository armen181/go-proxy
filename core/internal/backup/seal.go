package backup

import (
	"bufio"
	"bytes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/goproxy/goproxy-core/internal/config"
)

// A backup file is one line of JSON, the header, and then sealed chunks:
//
//	{"goproxyBackup":1,"kdf":"argon2id","t":3,"m":65536,"p":4,"salt":"…"}
//	chunk 0   empty: it tells a wrong passphrase from a damaged file
//	chunk 1…  64 KiB of the archive each, the last one shorter
//
// The key comes from the passphrase as for config.json (config.KDF). The
// chunks are laid out as in the age file format (STREAM): the nonce is the
// number of the chunk and a mark on the last one, so a file with a chunk
// changed, moved, left out or cut off does not open. The salt gives every file
// its own key, so no nonce is used twice with one key. The header is
// authenticated with every chunk.

const (
	// formatVersion is raised when older versions cannot read the file.
	formatVersion = 1
	chunkSize     = 64 << 10
	maxHeader     = 1 << 10
)

type header struct {
	Format int `json:"goproxyBackup"`
	config.KDF
}

// FileError says why a backup file cannot be used, in words for the owner.
type FileError struct{ Text string }

func (e *FileError) Error() string { return e.Text }

var (
	errNotBackup  = &FileError{"This is not a GoProxy backup file."}
	errNewer      = &FileError{"This backup was made by a newer GoProxy. Update this GoProxy, then try again."}
	errPassphrase = &FileError{"The passphrase does not open this file. Check it and try again."}
	errDamaged    = &FileError{"The file is damaged or not complete. Copy or download it again, or use another backup."}
	errTooBig     = &FileError{"The file is too big for a GoProxy backup."}
)

// newKDF is an indirection so that tests need not pay the full cost each time.
var newKDF = config.NewKDF

func nonce(size int, chunk uint64, last bool) []byte {
	n := make([]byte, size)
	binary.BigEndian.PutUint64(n[size-9:size-1], chunk)
	if last {
		n[size-1] = 1
	}
	return n
}

// sealer encrypts what is written to it. Close writes the last chunk.
type sealer struct {
	w     io.Writer
	aead  cipher.AEAD
	head  []byte
	chunk uint64
	buf   []byte
}

func newSealer(w io.Writer, passphrase string) (*sealer, error) {
	kdf, err := newKDF()
	if err != nil {
		return nil, err
	}
	head, err := json.Marshal(header{Format: formatVersion, KDF: kdf})
	if err != nil {
		return nil, err
	}
	s := &sealer{w: w, head: append(head, '\n')}
	if s.aead, err = kdf.Cipher(passphrase); err != nil {
		return nil, err
	}
	s.buf = make([]byte, 0, chunkSize+s.aead.Overhead())
	if _, err := w.Write(s.head); err != nil {
		return nil, err
	}
	return s, s.seal(false)
}

func (s *sealer) seal(last bool) error {
	_, err := s.w.Write(s.aead.Seal(s.buf[:0], nonce(s.aead.NonceSize(), s.chunk, last), s.buf, s.head))
	s.chunk++
	s.buf = s.buf[:0]
	return err
}

func (s *sealer) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		// A full chunk waits for more: it could be the last one.
		if len(s.buf) == chunkSize {
			if err := s.seal(false); err != nil {
				return 0, err
			}
		}
		k := min(chunkSize-len(s.buf), len(p))
		s.buf, p = append(s.buf, p[:k]...), p[k:]
	}
	return n, nil
}

func (s *sealer) Close() error { return s.seal(true) }

// opener decrypts a backup file. It hands out a chunk only after its check.
type opener struct {
	r     *bufio.Reader
	aead  cipher.AEAD
	head  []byte
	chunk uint64
	buf   []byte
	plain []byte // what is left of the present chunk
	last  bool
	// readErr is why the file could not be read (a lost connection), which
	// says nothing against its content.
	readErr error
}

func newOpener(r io.Reader, passphrase string) (*opener, error) {
	o := &opener{r: bufio.NewReaderSize(r, chunkSize)}
	line, err := o.r.Peek(maxHeader)
	if err != nil && err != io.EOF {
		return nil, o.failed(err)
	}
	end := bytes.IndexByte(line, '\n')
	var h header
	if end < 0 || json.Unmarshal(line[:end], &h) != nil || h.Format < 1 {
		return nil, errNotBackup
	}
	if h.Format > formatVersion {
		return nil, errNewer
	}
	// The costs come from a file that nothing has vouched for yet.
	if h.Name != config.KDFName || h.T < 1 || h.T > 10 || h.M < 8<<10 || h.M > 256<<10 || h.P < 1 || h.P > 16 || len(h.Salt) < 16 {
		return nil, errNotBackup
	}
	o.head = bytes.Clone(line[:end+1])
	if _, err := o.r.Discard(end + 1); err != nil {
		return nil, o.failed(err)
	}
	if o.aead, err = h.Cipher(passphrase); err != nil {
		return nil, err
	}
	o.buf = make([]byte, chunkSize+o.aead.Overhead())
	check := o.buf[:o.aead.Overhead()]
	if _, err := io.ReadFull(o.r, check); err != nil {
		return nil, o.failed(err)
	}
	if _, err := o.aead.Open(nil, nonce(o.aead.NonceSize(), 0, false), check, o.head); err != nil {
		return nil, errPassphrase
	}
	o.chunk = 1
	return o, nil
}

func (o *opener) Read(p []byte) (int, error) {
	for len(o.plain) == 0 {
		if o.last {
			return 0, io.EOF
		}
		if err := o.next(); err != nil {
			return 0, err
		}
	}
	n := copy(p, o.plain)
	o.plain = o.plain[n:]
	return n, nil
}

// next opens one more chunk. The one that nothing follows must be the last.
func (o *opener) next() error {
	n, err := io.ReadFull(o.r, o.buf)
	if err == nil {
		_, err = o.r.Peek(1)
		o.last = err == io.EOF
	} else {
		o.last = err == io.ErrUnexpectedEOF
	}
	if err != nil && !o.last {
		return o.failed(err)
	}
	o.plain, err = o.aead.Open(o.buf[:0], nonce(o.aead.NonceSize(), o.chunk, o.last), o.buf[:n], o.head)
	if err != nil {
		o.last = false
		return errDamaged
	}
	o.chunk++
	return nil
}

// failed is what an error of reading the file means.
func (o *opener) failed(err error) error {
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return errDamaged
	}
	var big *http.MaxBytesError
	if errors.As(err, &big) {
		err = errTooBig
	}
	o.readErr = err
	return err
}

// explain turns an error of unpacking the archive into one for the owner.
func (o *opener) explain(err error) error {
	if o.readErr != nil {
		return o.readErr
	}
	var fe *FileError
	if errors.As(err, &fe) {
		return fe
	}
	return errDamaged
}
