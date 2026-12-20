package mockprovider

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
)

// record is one line of the journal file: a charge and its idempotency key.
type record struct {
	Key string `json:"key"`
	Charge
}

// UseFile makes charges survive restarts, as they do at a real provider.
// It loads the charges saved in path (creating the file if needed) and
// from then on appends every new charge to it before answering.
//
// The file is JSON Lines, one charge per line, only ever appended to.
// A line that does not parse stops the start: better no provider than
// one that has silently forgotten a charge.
func (s *Server) UseFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	sc := bufio.NewScanner(f)
	for line := 1; sc.Scan(); line++ {
		var r record
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			_ = f.Close()
			return fmt.Errorf("%s line %d: %w", path, line, err)
		}
		s.charges[r.Key] = r.Charge
	}
	if err := sc.Err(); err != nil {
		_ = f.Close()
		return fmt.Errorf("read %s: %w", path, err)
	}
	s.file = f
	return nil
}

// Close closes the journal file, if there is one.
func (s *Server) Close() error {
	if s.file == nil {
		return nil
	}
	return s.file.Close()
}

// save appends one charge to the journal and waits until it is on disk
// (fsync). Called under s.mu, so lines never interleave.
func (s *Server) save(key string, c Charge) error {
	if s.file == nil {
		return nil // memory only, as in unit tests
	}
	b, err := json.Marshal(record{Key: key, Charge: c})
	if err != nil {
		return err
	}
	if _, err := s.file.Write(append(b, '\n')); err != nil {
		return err
	}
	return s.file.Sync()
}
