package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

type snapshot struct {
	Stack    string            `json:"stack"`
	AsOf     time.Time         `json:"asOf"`
	Provided map[string]record `json:"provided"`
}

type record struct {
	Provider string           `json:"provider"`
	Kind     string           `json:"kind"`
	Name     string           `json:"name"`
	Waiting  string           `json:"waiting"`
	Declared bool             `json:"declared"`
	Changes  []jsontext.Value `json:"changes"`
	Observed struct {
		ID         string            `json:"id"`
		Kind       string            `json:"kind"`
		Name       string            `json:"name"`
		IDs        map[string]string `json:"ids"`
		Owned      bool              `json:"owned"`
		Adoptable  bool              `json:"adoptable"`
		Exists     bool              `json:"exists"`
		Unfinished bool              `json:"unfinished"`
		State      jsontext.Value    `json:"state"`
	} `json:"observed"`
}

func openReadOnly(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: "mode=ro&_pragma=query_only(1)"}
	return sql.Open("sqlite", u.String())
}

// Mamela hashes the exact canonical bytes. Never skip a corrupt row to
// report an older observation as current.
func latest(path, stack string) (snapshot, error) {
	db, err := openReadOnly(path)
	if err != nil {
		return snapshot{}, err
	}
	defer db.Close()
	rows, err := db.Query("SELECT digest, canonical FROM snapshots ORDER BY created_ms DESC, rowid DESC")
	if err != nil {
		return snapshot{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var digest string
		var data []byte
		if err := rows.Scan(&digest, &data); err != nil {
			return snapshot{}, errors.New("unreadable snapshot row")
		}
		if fmt.Sprintf("sha256:%x", sha256.Sum256(data)) != digest {
			return snapshot{}, errors.New("snapshot digest mismatch")
		}
		var header struct {
			Stack string `json:"stack"`
		}
		if err := json.Unmarshal(data, &header); err != nil {
			return snapshot{}, errors.New("cannot decode snapshot header")
		}
		if header.Stack != stack {
			continue
		}
		var s snapshot
		if err := json.Unmarshal(data, &s); err != nil {
			return snapshot{}, errors.New("cannot decode saved snapshot")
		}
		if s.AsOf.IsZero() || s.Provided == nil {
			return snapshot{}, errors.New("incomplete snapshot")
		}
		return s, nil
	}
	if err := rows.Err(); err != nil {
		return snapshot{}, err
	}
	return snapshot{}, errors.New("no saved snapshot for this stack")
}
