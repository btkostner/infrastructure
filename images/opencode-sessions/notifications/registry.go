package notifications

import (
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const bindingTTL = 30 * 24 * time.Hour
const bindingLimit = 256

var ErrPairing = errors.New("invalid notification pairing")
var ErrConflict = errors.New("notification callback is paired to another device")
var ErrCapacity = errors.New("notification pairing capacity reached")

type binding struct {
	Ref             string    `json:"ref"`
	PhonePublicKey  string    `json:"phonePublicKey"`
	ServerPublicKey string    `json:"serverPublicKey"`
	Key             []byte    `json:"key"`
	CreatedAt       time.Time `json:"createdAt"`
}
type latestBinding struct {
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"createdAt"`
}
type registryState struct {
	Version  int                      `json:"version"`
	Bindings map[string]binding       `json:"bindings"`
	Latest   map[string]latestBinding `json:"latest"`
}

type Registry struct {
	path string
	mu   sync.Mutex
	state registryStateStore
}


func OpenRegistry(path string) (*Registry, error) {
	if path == "" {
		return nil, errors.New("notification registry path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	return &Registry{path: path}, nil
}
func callbackID(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
func deviceID(ref, key string) string {
	sum := sha256.Sum256([]byte(ref + ":" + key))
	return hex.EncodeToString(sum[:])
}
func validateRegistryState(state *registryState) error {
	if state.Version != 1 || state.Bindings == nil || state.Latest == nil {
		return errors.New("corrupt notification registry state")
	}
	for id, row := range state.Bindings {
		if len(id) != 64 || len(row.Key) != 32 || row.CreatedAt.IsZero() || !validRef.MatchString(row.Ref) {
			return errors.New("corrupt notification binding")
		}
		if _, err := phonePublicKey(row.Ref, row.PhonePublicKey); err != nil {
			return errors.New("corrupt notification phone key")
		}
		server, err := base64.StdEncoding.Strict().DecodeString(row.ServerPublicKey)
		if err != nil || base64.StdEncoding.EncodeToString(server) != row.ServerPublicKey {
			return errors.New("corrupt notification server key")
		}
		if _, err = ecdh.P256().NewPublicKey(server); err != nil {
			return errors.New("corrupt notification public key")
		}
	}
	for device, latest := range state.Latest {
		if len(device) != 64 || latest.URL == "" || latest.CreatedAt.IsZero() {
			return errors.New("corrupt notification renewal state")
		}
	}
	return nil
}
func (r *Registry) withLock(fn func(*registryState) error) error {
	if r.state != nil {
		return r.state.withLock(fn)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	lock, err := os.OpenFile(r.path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	state := registryState{Version: 1, Bindings: map[string]binding{}, Latest: map[string]latestBinding{}}
	data, err := os.ReadFile(r.path)
	if err == nil {
		if err = json.Unmarshal(data, &state); err != nil {
			return fmt.Errorf("decode notification registry: %w", err)
		}
		if state.Version != 1 {
			return fmt.Errorf("unsupported notification registry version %d", state.Version)
		}
		if state.Bindings == nil || state.Latest == nil {
			return errors.New("corrupt notification registry state")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = validateRegistryState(&state); err != nil {
		return err
	}
	if err = fn(&state); err != nil {
		return err
	}
	return writeRegistry(r.path, state)
}
func writeRegistry(path string, state registryState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".notifications-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(name, path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
func (r *Registry) Pair(callbackURL, ref, phoneKey string, now time.Time) (string, error) {
	phone, err := phonePublicKey(ref, phoneKey)
	if err != nil {
		return "", err
	}
	var serverKey string
	err = r.withLock(func(state *registryState) error {
		id := callbackID(callbackURL)
		if old, ok := state.Bindings[id]; ok && now.Sub(old.CreatedAt) < bindingTTL {
			if old.Ref != ref || old.PhonePublicKey != phoneKey {
				return ErrConflict
			}
			serverKey = old.ServerPublicKey
			device := deviceID(ref, phoneKey)
			latest := state.Latest[device]
			if now.Sub(latest.CreatedAt) >= bindingTTL || now.Sub(latest.CreatedAt) == 0 || latest.URL == callbackURL {
				state.Latest[device] = latestBinding{URL: callbackURL, CreatedAt: old.CreatedAt}
			}
			return nil
		}
		for key, row := range state.Bindings {
			if now.Sub(row.CreatedAt) >= bindingTTL {
				clear(row.Key)
				delete(state.Bindings, key)
			}
		}
		if len(state.Bindings) >= bindingLimit {
			return ErrCapacity
		}
		var reusable *binding
		for _, row := range state.Bindings {
			if row.Ref == ref && row.PhonePublicKey == phoneKey {
				copy := row
				reusable = &copy
				break
			}
		}
		row := binding{Ref: ref, PhonePublicKey: phoneKey, CreatedAt: now}
		if reusable != nil {
			row.ServerPublicKey = reusable.ServerPublicKey
			row.Key = append([]byte(nil), reusable.Key...)
		} else {
			row.ServerPublicKey, row.Key, err = deriveBinding(ref, phone)
			if err != nil {
				return err
			}
		}
		state.Bindings[id] = row
		device := deviceID(ref, phoneKey)
		latest := state.Latest[device]
		if latest.URL == "" || !now.Equal(latest.CreatedAt) {
			state.Latest[device] = latestBinding{URL: callbackURL, CreatedAt: now}
		}
		serverKey = row.ServerPublicKey
		return nil
	})
	return serverKey, err
}
func (r *Registry) current(callbackURL string, now time.Time) (string, error) {
	var current string
	err := r.withLock(func(state *registryState) error {
		row, ok := state.Bindings[callbackID(callbackURL)]
		if !ok {
			current = callbackURL
			return nil
		}
		if now.Before(row.CreatedAt) || now.Sub(row.CreatedAt) >= bindingTTL {
			return errors.New("stale notification pairing state")
		}
		latest, ok := state.Latest[deviceID(row.Ref, row.PhonePublicKey)]
		if !ok || latest.URL == "" || now.Before(latest.CreatedAt) || now.Sub(latest.CreatedAt) >= bindingTTL {
			return errors.New("stale notification pairing state")
		}
		newer, ok := state.Bindings[callbackID(latest.URL)]
		if !ok || now.Before(newer.CreatedAt) || now.Sub(newer.CreatedAt) >= bindingTTL || newer.Ref != row.Ref || newer.PhonePublicKey != row.PhonePublicKey {
			return errors.New("stale notification pairing state")
		}
		current = latest.URL
		return nil
	})
	if err != nil { return "", err }
	if current == "" { return "", errors.New("notification registry did not resolve callback") }
	return current, nil
}
func (r *Registry) get(callbackURL string, now time.Time) (*binding, error) {
	var found *binding
	err := r.withLock(func(state *registryState) error {
		id := callbackID(callbackURL)
		row, ok := state.Bindings[id]
		if ok && now.Sub(row.CreatedAt) < bindingTTL {
			copy := row
			copy.Key = append([]byte(nil), row.Key...)
			found = &copy
		}
		if ok && now.Sub(row.CreatedAt) >= bindingTTL {
			clear(row.Key)
			delete(state.Bindings, id)
		}
		return nil
	})
	return found, err
}
func (r *Registry) removeMatching(callbackURL string, expected *binding) error {
	return r.withLock(func(state *registryState) error {
		id := callbackID(callbackURL)
		row, ok := state.Bindings[id]
		if ok && row.Ref == expected.Ref && row.PhonePublicKey == expected.PhonePublicKey && row.CreatedAt.Equal(expected.CreatedAt) {
			clear(row.Key)
			delete(state.Bindings, id)
			device := deviceID(row.Ref, row.PhonePublicKey)
			if state.Latest[device].URL == callbackURL {
				delete(state.Latest, device)
			}
		}
		return nil
	})
}
