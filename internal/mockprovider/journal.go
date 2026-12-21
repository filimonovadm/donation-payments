package mockprovider

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
)

type record struct {
	Key string `json:"key"`
	Charge
}

// UseFile loads and then appends to a JSON Lines journal. A bad line stops
// the start: better no provider than one that forgot a charge.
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

func (s *Server) Close() error {
	if s.file == nil {
		return nil
	}
	return s.file.Close()
}

// save appends and fsyncs; called under s.mu.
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
