// Where API keys live: the system's own key store, or a file locked with a passphrase where there is none.
package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/zalando/go-keyring"
)

const (
	keyService = "Llamaboard-go"
	vaultRef   = "vault:" // what endpoints.json holds instead of a key, followed by its last characters
	passEnv    = "LLAMABOARD_PASSPHRASE"
)

var (
	errLocked  = errors.New("the key file is locked; enter its passphrase in Settings or set " + passEnv)
	errNoStore = errors.New("this computer has no key store the app can use; set a passphrase for the key file in Settings, or enter $NAME to read the key from an environment variable")
)

var kdfRounds = 600_000 // PBKDF2-HMAC-SHA256; a new file remembers its own number

// Vault keeps secrets by name. Nothing is ever written in plain text.
type Vault struct {
	mu    sync.Mutex
	path  string
	space string // two data folders do not share entries in the system's store
	doc   vaultFile
	gcm   cipher.AEAD // set once the passphrase was right
	pass  string      // for the app's own processes, see Scheduler
}

type vaultFile struct {
	Schema int               `json:"schema"`
	Salt   []byte            `json:"salt"`
	Rounds int               `json:"rounds"`
	Check  []byte            `json:"check"` // sealed, so a wrong passphrase is noticed before it is used
	Items  map[string][]byte `json:"items"`
}

func newVault(home string) (*Vault, error) {
	v := &Vault{path: filepath.Join(home, "vault.json"), space: sha([]byte(home))[:8] + "/"}
	if err := readDoc(v.path, &v.doc); err != nil {
		return nil, err
	}
	if pass := os.Getenv(passEnv); pass != "" {
		noteSecret(pass)
		return v, v.unlock(pass)
	}
	return v, nil
}

// unlock opens the key file, or creates it the first time.
func (v *Vault) unlock(pass string) error {
	if len(pass) < 8 {
		return errors.New("the passphrase needs at least 8 characters")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	fresh := v.doc.Salt == nil
	if fresh {
		v.doc = vaultFile{Schema: schema, Salt: make([]byte, 16), Rounds: kdfRounds, Items: map[string][]byte{}}
		rand.Read(v.doc.Salt)
	}
	key, err := pbkdf2.Key(sha256.New, pass, v.doc.Salt, v.doc.Rounds, 32)
	if err != nil {
		return err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	if fresh {
		v.gcm = gcm
		v.doc.Check = v.seal("check", "ok")
		if err := v.save(); err != nil {
			v.gcm, v.doc = nil, vaultFile{}
			return err
		}
		v.pass = pass
		return nil
	}
	if _, err := open(gcm, "check", v.doc.Check); err != nil {
		return errors.New("this is not the passphrase of the key file")
	}
	v.gcm, v.pass = gcm, pass
	return nil
}

func (v *Vault) typed() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.pass
}

// seal and open bind a value to its name, so entries cannot be swapped inside the file.
func (v *Vault) seal(name, text string) []byte {
	nonce := make([]byte, v.gcm.NonceSize())
	rand.Read(nonce)
	return v.gcm.Seal(nonce, nonce, []byte(text), []byte(name))
}

func open(gcm cipher.AEAD, name string, b []byte) (string, error) {
	n := gcm.NonceSize()
	if len(b) < n {
		return "", errors.New("the key file is damaged")
	}
	text, err := gcm.Open(nil, b[:n], b[n:], []byte(name))
	return string(text), err
}

func (v *Vault) save() error { // needs the lock
	b, err := json.MarshalIndent(v.doc, "", " ")
	if err != nil {
		return err
	}
	return writeAtomic(v.path, b, 0o600)
}

// put stores a secret. A key file that exists was the user's choice and wins over the system's store.
func (v *Vault) put(name, secret string) error {
	noteSecret(secret)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.doc.Salt == nil {
		err := keyring.Set(keyService, v.space+name, secret)
		if errors.Is(err, keyring.ErrSetDataTooBig) {
			return errors.New("this key is too long for the system's key store")
		}
		if err != nil {
			logger.Warn("the system's key store refused a key", "error", err)
			return errNoStore
		}
		return nil
	}
	if v.gcm == nil {
		return errLocked
	}
	old, had := v.doc.Items[name]
	v.doc.Items[name] = v.seal(name, secret)
	err := v.save()
	if err != nil {
		if delete(v.doc.Items, name); had {
			v.doc.Items[name] = old
		}
	}
	return err
}

func (v *Vault) get(name string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var text string
	var err error
	if b, ok := v.doc.Items[name]; ok {
		if v.gcm == nil {
			return "", errLocked
		}
		text, err = open(v.gcm, name, b)
	} else {
		text, err = keyring.Get(keyService, v.space+name)
	}
	if err != nil {
		return "", fmt.Errorf("the stored key could not be read (%w); enter it again", err)
	}
	noteSecret(text)
	return text, nil
}

func (v *Vault) has(name string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.doc.Items[name]; ok {
		return true
	}
	_, err := keyring.Get(keyService, v.space+name)
	return err == nil
}

func (v *Vault) drop(name string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.doc.Items[name]; ok {
		delete(v.doc.Items, name)
		if err := v.save(); err != nil {
			logger.Warn("a key could not be removed from the key file", "error", err)
		}
	}
	if err := keyring.Delete(keyService, v.space+name); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		logger.Info("the system's key store has nothing to remove", "error", err)
	}
}

func (v *Vault) status() map[string]any {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.doc.Salt != nil {
		return map[string]any{"kind": "file", "name": "key file (AES-256-GCM)", "locked": v.gcm == nil}
	}
	name := map[string]string{"windows": "Windows Credential Manager", "darwin": "macOS Keychain"}[runtime.GOOS]
	if name == "" {
		name = "Secret Service"
	}
	return map[string]any{"kind": "system", "name": name, "locked": false}
}

var dollarRef = regexp.MustCompile(`^\$\{?([A-Za-z_][A-Za-z0-9_]*)\}?$`)

// protect turns what the user typed into what may be stored: a reference to the vault or to a variable.
func (v *Vault) protect(name, typed string) (string, error) {
	if m := dollarRef.FindStringSubmatch(typed); m != nil {
		return "env:" + m[1], nil
	}
	if typed == "" || envRef.MatchString(typed) || strings.HasPrefix(typed, vaultRef) {
		return typed, nil
	}
	if err := v.put(name, typed); err != nil {
		return "", err
	}
	tail := ""
	if len(typed) >= 12 {
		tail = typed[len(typed)-4:]
	}
	return vaultRef + tail, nil
}

// reveal is the opposite of protect.
func (v *Vault) reveal(name, ref string) (string, error) {
	if strings.HasPrefix(ref, vaultRef) {
		return v.get(name)
	}
	return resolveKey(ref)
}

// otherSecrets are the keys in the vault that belong to no model server.
var otherSecrets = []string{"search", "telegram", "discord", "webhook"}

func (s *Server) vaultRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/vault", api(func(r *http.Request) (any, error) { return s.vault.status(), nil }))
	m.HandleFunc("PUT /api/secrets/{name}", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ Value string }](r)
		name := r.PathValue("name")
		if err != nil {
			return nil, err
		}
		if !slices.Contains(otherSecrets, name) {
			return nil, errors.New("unknown name")
		}
		noteSecret(in.Value)
		if in.Value = strings.TrimSpace(in.Value); in.Value == "" {
			s.vault.drop(name)
			return nil, nil
		}
		return nil, s.vault.put(name, in.Value)
	}))
	m.HandleFunc("GET /api/secrets", api(func(r *http.Request) (any, error) {
		out := map[string]bool{}
		for _, n := range otherSecrets {
			out[n] = s.vault.has(n)
		}
		return out, nil
	}))
	m.HandleFunc("POST /api/vault/unlock", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ Passphrase string }](r)
		if err != nil {
			return nil, err
		}
		noteSecret(in.Passphrase)
		if err := s.vault.unlock(in.Passphrase); err != nil {
			return nil, err
		}
		s.eps.migrate()
		s.openSavedAPI()
		for _, kind := range channelKinds {
			s.channels.open(kind)
		}
		s.Poke()
		return s.vault.status(), nil
	}))
}
