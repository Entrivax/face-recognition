// Package db persists the face database in a single bbolt file (default
// data/faces.db) and mirrors it in memory for lock-protected reads. A JSON
// interchange file (embeddings.json next to the database file) keeps the
// store human-readable: it is imported whenever the store is empty (so
// deleting the bbolt file and restarting re-imports it) and written by
// Export / `recogn export`.
//
// The bbolt file maps people (stable ID + display name) to the set of face
// embeddings computed from their enrolled photos. It is deliberately simple
// so the dataset is easy to expand: add a folder under people/ and
// re-enroll, or upload photos through the API. Schema v2 groups persons into
// repositories (the repos bucket + Person.RepoID); persons without a repo
// (RepoID "") are legacy and are only reachable through the pre-repo
// methods, while repo persons get their own scope via the repo API.
package db

import (
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	bolt "go.etcd.io/bbolt"
	boltErr "go.etcd.io/bbolt/errors"
	"golang.org/x/text/unicode/norm"
)

// Photo records one enrolled image and the embedding derived from it. Hash is
// the content hash used to skip re-embedding unchanged files on re-enroll.
type Photo struct {
	Path      string    `json:"path"`      // file name, relative to the person's folder under the people dir
	Hash      string    `json:"hash"`      // sha1 of file bytes
	Embedding []float32 `json:"embedding"` // 512-d ArcFace embedding
}

// BirthDate is a partially-known birthdate: any component may be nil when
// unknown (pointers, not zero sentinels, so stored values survive
// round-trips). Range and calendar validation happens in the API layer; the
// store is deliberately permissive.
type BirthDate struct {
	Year  *int `json:"year,omitempty"`
	Month *int `json:"month,omitempty"`
	Day   *int `json:"day,omitempty"`
}

// PersonMeta is the optional descriptive metadata kept for a person and
// consulted by the UI's details view and list filter. Everything is optional; a meta with no
// content at all is stored as nil so records stay clean. It travels on the
// Person record (same bbolt bucket / JSON interchange), which means a rescan
// or photo change cannot lose it, a rename keeps it, and removing the person
// removes it with the record.
type PersonMeta struct {
	Aliases     []string   `json:"aliases,omitempty"`
	Birth       *BirthDate `json:"birthdate,omitempty"`
	URLs        []string   `json:"urls,omitempty"`
	Description string     `json:"description,omitempty"`
}

// IsEmpty reports whether m carries no content at all.
func (m *PersonMeta) IsEmpty() bool {
	if m == nil {
		return true
	}
	if m.Birth != nil && (m.Birth.Year != nil || m.Birth.Month != nil || m.Birth.Day != nil) {
		return false
	}
	return m.Description == "" && len(m.Aliases) == 0 && len(m.URLs) == 0
}

// Person is one enrolled identity. RepoID names the repository the person
// belongs to (schema v2); "" is a legacy/unassigned person, reachable only
// through the pre-repo (legacy) methods.
type Person struct {
	ID       string      `json:"id"`
	Name     string      `json:"name"`
	RepoID   string      `json:"repo_id,omitempty"`
	Photos   []Photo     `json:"photos"`
	Thumb    string      `json:"thumb,omitempty"`     // face thumbnail sidecar file name in ThumbDir
	ThumbSrc string      `json:"thumb_src,omitempty"` // enrolled photo the thumbnail was generated from
	Meta     *PersonMeta `json:"meta,omitempty"`      // optional descriptive metadata (aliases, birthdate, URLs, description)
}

// DB is the on-disk face database plus its in-memory mirror. The zero value
// is not ready; use Open. The DB must not be used after Close.
type DB struct {
	path string // bbolt file
	mu   sync.RWMutex
	data fileFormat // in-memory mirror, updated only after a committed write
	bdb  *bolt.DB
}

// Sentinel errors returned by mutating methods; test with errors.Is.
var (
	ErrPersonNotFound = errors.New("person not found")
	ErrNameTaken      = errors.New("person name already in use")
	ErrIDTaken        = errors.New("person id already in use")
)

// fileFormat is the JSON interchange document schema (versioned for future
// migrations; see interchangeVersion). Threshold is an additive, optional
// setting: nil when never set (older files and fresh databases), and a
// pointer so an explicitly stored 0 survives. The same shape serves as the
// DB's in-memory mirror.
type fileFormat struct {
	Version   int       `json:"version"`
	Repos     []*Repo   `json:"repos"`
	People    []*Person `json:"people"`
	Threshold *float64  `json:"threshold,omitempty"`
}

// Bucket and meta-key names inside the bbolt file.
var (
	bktMeta   = []byte("meta")
	bktPeople = []byte("people")
	bktPhotos = []byte("photos")
	bktRepos  = []byte("repos")

	metaVersionKey   = []byte("version")
	metaThresholdKey = []byte("threshold")

	// dbVersion is the bbolt layout version stored in the meta bucket. v2
	// adds the repos bucket and person RepoID fields; a stored v1 is
	// migrated on open by rewriting the marker — persons keep RepoID ""
	// (legacy/unassigned) and a newer marker fails Open loudly.
	dbVersion = uint32(2)

	// interchangeVersion is the version written to the JSON interchange
	// document. v1 documents (no repos key) are still imported — their
	// persons land as legacy (RepoID "") — while a document claiming a
	// newer version fails Open loudly instead of being mis-read.
	interchangeVersion = 2

	// interchangeName is the JSON interchange file, looked up next to the
	// bbolt file (data/embeddings.json for a DB at data/faces.db).
	interchangeName = "embeddings.json"

	// openTimeout bounds how long Open waits for the file lock held by
	// another process, so a double start fails fast instead of hanging.
	openTimeout = 3 * time.Second
)

// Open opens (creating if needed) the bbolt database at path, loads its
// contents into memory, and imports the JSON interchange file (embeddings.json
// next to path) if the store is empty. The JSON file is left in place and
// never modified by the import, so deleting the bbolt file and restarting
// re-imports it. Open fails if a JSON file exists but cannot be parsed
// (failing loudly beats silently starting empty).
func Open(path string) (*DB, error) {
	d := &DB{path: path}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}
	bdb, err := bolt.Open(path, 0o644, &bolt.Options{Timeout: openTimeout})
	if err != nil {
		return nil, fmt.Errorf("open db %s (locked by another process?): %w", path, err)
	}
	d.bdb = bdb
	if err := bdb.Update(func(tx *bolt.Tx) error {
		mb, err := tx.CreateBucketIfNotExists(bktMeta)
		if err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(bktPeople); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(bktPhotos); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(bktRepos); err != nil {
			return err
		}
		v := mb.Get(metaVersionKey)
		switch {
		case len(v) == 0:
			// Fresh store: stamp the current version.
			var b [4]byte
			binary.LittleEndian.PutUint32(b[:], dbVersion)
			return mb.Put(metaVersionKey, b[:])
		case len(v) != 4:
			// Corrupt or unknown marker length: left untouched, exactly as
			// before (load ignores non-4-byte markers).
			return nil
		}
		ver := binary.LittleEndian.Uint32(v)
		if ver > dbVersion {
			return fmt.Errorf("unsupported database version %d (want %d)", ver, dbVersion)
		}
		if ver == dbVersion {
			return nil
		}
		// Older store (v1): migrate the marker to the current layout. The
		// repos bucket was created above; persons keep RepoID ""
		// (legacy/unassigned), so every legacy accessor keeps finding them.
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], dbVersion)
		return mb.Put(metaVersionKey, b[:])
	}); err != nil {
		bdb.Close()
		return nil, fmt.Errorf("init db %s: %w", path, err)
	}
	if err := d.load(); err != nil {
		bdb.Close()
		return nil, err
	}
	if err := d.importJSONIfNeeded(); err != nil {
		bdb.Close()
		return nil, err
	}
	return d, nil
}

// Close releases the bbolt file lock. The DB must not be used afterwards.
func (d *DB) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.bdb == nil {
		return nil
	}
	err := d.bdb.Close()
	d.bdb = nil
	return err
}

// Path returns the backing bbolt file path.
func (d *DB) Path() string { return d.path }

// interchangePath returns the JSON interchange file path: embeddings.json in
// the database file's directory.
func (d *DB) interchangePath() string {
	return filepath.Join(filepath.Dir(d.path), interchangeName)
}

// load rebuilds the in-memory mirror from the bbolt file. Used only while
// opening, before the DB is shared.
func (d *DB) load() error {
	d.data = fileFormat{Version: interchangeVersion}
	return d.bdb.View(func(tx *bolt.Tx) error {
		mb := tx.Bucket(bktMeta)
		if v := mb.Get(metaVersionKey); len(v) == 4 {
			if ver := binary.LittleEndian.Uint32(v); ver != dbVersion {
				return fmt.Errorf("unsupported database version %d (want %d)", ver, dbVersion)
			}
		}
		if v := mb.Get(metaThresholdKey); len(v) == 8 {
			f := float64FromBytes(v)
			d.data.Threshold = &f
		}
		rb := tx.Bucket(bktRepos)
		if err := rb.ForEach(func(id, v []byte) error {
			var r Repo
			if err := json.Unmarshal(v, &r); err != nil {
				return fmt.Errorf("decode repo %q: %w", id, err)
			}
			d.data.Repos = append(d.data.Repos, &r)
			return nil
		}); err != nil {
			return err
		}
		pb := tx.Bucket(bktPeople)
		phb := tx.Bucket(bktPhotos)
		return pb.ForEach(func(id, v []byte) error {
			var p Person
			if err := json.Unmarshal(v, &p); err != nil {
				return fmt.Errorf("decode person %q: %w", id, err)
			}
			p.Photos = nil
			if sb := phb.Bucket(id); sb != nil {
				if err := sb.ForEach(func(k, val []byte) error {
					hash, emb, err := decodePhoto(val)
					if err != nil {
						return fmt.Errorf("decode photo %q of %q: %w", k, p.Name, err)
					}
					p.Photos = append(p.Photos, Photo{Path: string(k), Hash: hash, Embedding: emb})
					return nil
				}); err != nil {
					return err
				}
			}
			sort.Slice(p.Photos, func(i, j int) bool { return p.Photos[i].Path < p.Photos[j].Path })
			d.data.People = append(d.data.People, &p)
			return nil
		})
	})
}

// importJSONIfNeeded imports the JSON interchange file into the bbolt store
// when the store has neither people nor repos (a store that already holds
// either is in use). The file is read but never renamed or rewritten; on
// parse failure Open fails, so corrupt data is never silently dropped.
func (d *DB) importJSONIfNeeded() error {
	if len(d.data.People) != 0 || len(d.data.Repos) != 0 {
		return nil // already initialized: never resurrect the stale copy
	}
	jsonPath := d.interchangePath()
	b, err := os.ReadFile(jsonPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read %s: %w", jsonPath, err)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil // empty file: nothing to import
	}
	var ff fileFormat
	if err := json.Unmarshal(b, &ff); err != nil {
		return fmt.Errorf("parse %s: %w", jsonPath, err)
	}
	if ff.Version > interchangeVersion {
		return fmt.Errorf("parse %s: unsupported interchange version %d (want <= %d)", jsonPath, ff.Version, interchangeVersion)
	}
	err = d.bdb.Update(func(tx *bolt.Tx) error {
		// Repos import leniently, like people: records without an ID are
		// skipped, everything else is stored as-is. v1 documents carry no
		// repos at all, so their persons land as legacy (RepoID "").
		rb := tx.Bucket(bktRepos)
		for _, r := range ff.Repos {
			if r == nil || strings.TrimSpace(r.ID) == "" {
				continue
			}
			v, err := json.Marshal(*r)
			if err != nil {
				return err
			}
			if err := rb.Put([]byte(r.ID), v); err != nil {
				return err
			}
		}
		pb := tx.Bucket(bktPeople)
		phb := tx.Bucket(bktPhotos)
		for _, p := range ff.People {
			if p == nil || strings.TrimSpace(p.Name) == "" {
				continue
			}
			id := p.ID
			if id == "" {
				id = newID(p.Name)
			}
			// Copy the parsed record (metadata included); photos go into
			// their own bucket below, so the people record stays lean.
			rec := *p
			rec.ID = id
			rec.Photos = nil
			v, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			if err := pb.Put([]byte(id), v); err != nil {
				return err
			}
			sb, err := phb.CreateBucketIfNotExists([]byte(id))
			if err != nil {
				return err
			}
			for _, ph := range p.Photos {
				if err := sb.Put([]byte(ph.Path), encodePhoto(ph.Hash, ph.Embedding)); err != nil {
					return err
				}
			}
		}
		if ff.Threshold != nil {
			return tx.Bucket(bktMeta).Put(metaThresholdKey, float64Bytes(*ff.Threshold))
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("import %s: %w", jsonPath, err)
	}
	if err := d.load(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "db: imported %d people from %s (file left in place; 'recogn export' refreshes it)\n",
		len(d.data.People), jsonPath)
	return nil
}

// Export writes the JSON interchange file to the default location
// (embeddings.json next to the database) and returns its path.
func (d *DB) Export() (string, error) { return d.ExportTo("") }

// ExportTo writes the JSON interchange file to path (empty means the default
// location) and returns the path used. The write is atomic (temp file +
// rename) and never touches the bbolt store. Repos and people are written
// name-sorted, so repeated exports produce byte-stable files that diff
// cleanly.
func (d *DB) ExportTo(path string) (string, error) {
	if path == "" {
		path = d.interchangePath()
	}
	d.mu.RLock()
	doc := fileFormat{
		Version:   d.data.Version,
		Threshold: d.data.Threshold,
		Repos:     make([]*Repo, len(d.data.Repos)),
		People:    make([]*Person, len(d.data.People)),
	}
	for i, r := range d.data.Repos {
		// Repo holds no reference fields, so a struct copy is already
		// deep; the explicit copy keeps the mirror independent of any
		// mutation a caller might make to the document before it is
		// marshalled.
		cp := *r
		doc.Repos[i] = &cp
	}
	for i, p := range d.data.People {
		// Deep copy (not just the struct): the JSON is marshalled after the
		// lock is released, so the Photos slice must not alias the live
		// mirror a concurrent writer may sort or shift (M6).
		doc.People[i] = copyPersonLocked(p)
	}
	d.mu.RUnlock()
	// Repos are written name-sorted like the people, so repeated exports
	// produce byte-stable files that diff cleanly.
	sort.Slice(doc.Repos, func(i, j int) bool {
		if doc.Repos[i].Name != doc.Repos[j].Name {
			return doc.Repos[i].Name < doc.Repos[j].Name
		}
		return doc.Repos[i].ID < doc.Repos[j].ID
	})
	sort.Slice(doc.People, func(i, j int) bool {
		if doc.People[i].Name != doc.People[j].Name {
			return doc.People[i].Name < doc.People[j].Name
		}
		return doc.People[i].ID < doc.People[j].ID
	})
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", err
	}
	return path, nil
}

// Threshold returns the persisted match threshold, or nil when none was ever
// stored. Callers fall back to the environment/default when nil.
func (d *DB) Threshold() *float64 {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.data.Threshold
}

// SetThreshold persists the match threshold in the database. The engine's
// in-memory threshold is updated separately by the caller.
func (d *DB) SetThreshold(t float64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	err := d.bdb.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bktMeta).Put(metaThresholdKey, float64Bytes(t))
	})
	if err != nil {
		return err
	}
	v := t
	d.data.Threshold = &v
	return nil
}

// copyPersonLocked returns a deep copy of p for handing to callers: the
// Photos slice gets its own backing array, so a reader iterating (or
// mutating) the copy never races the in-place writes addPhoto/RemovePhoto
// perform on the live mirror (SECURITY-REVIEW.md M6), and the Meta struct is
// duplicated with fresh Aliases/URLs backing arrays for the same reason. The
// caller must hold d.mu (at least RLock). Embedding backing arrays stay
// shared on purpose: the store never mutates an embedding after the Photo is
// created.
func copyPersonLocked(p *Person) *Person {
	cp := *p
	cp.Photos = append([]Photo(nil), p.Photos...)
	cp.Meta = cloneMeta(p.Meta)
	return &cp
}

// cloneMeta duplicates a PersonMeta value (struct + Aliases/URLs slices +
// BirthDate struct), returning nil for nil/empty input. Used both for the
// copies handed to callers and for storing caller-supplied values so the
// mirror never aliases data the caller may still mutate.
func cloneMeta(m *PersonMeta) *PersonMeta {
	if m == nil {
		return nil
	}
	c := *m
	c.Aliases = append([]string(nil), m.Aliases...)
	c.URLs = append([]string(nil), m.URLs...)
	if m.Birth != nil {
		b := *m.Birth
		c.Birth = &b
	}
	return &c
}

// People returns a copy of all people, sorted by name case- and
// diacritics-insensitively ("Émile" orders as "emile"). Names whose fold keys
// tie (possible: EqualFold lookups are diacritics-sensitive, so "Jose" and
// "José" can coexist) fall back to raw byte order for determinism.
func (d *DB) People() []Person {
	d.mu.RLock()
	defer d.mu.RUnlock()
	// Sort keyed rows (not the values and keys in parallel slices): sort.Slice
	// permutes the element slice, so a side key array would desync mid-sort.
	type keyed struct {
		key    string
		person Person
	}
	rows := make([]keyed, 0, len(d.data.People))
	for _, p := range d.data.People {
		rows = append(rows, keyed{key: foldKey(p.Name), person: *copyPersonLocked(p)})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].key != rows[j].key {
			return rows[i].key < rows[j].key
		}
		return rows[i].person.Name < rows[j].person.Name
	})
	out := make([]Person, len(rows))
	for i, r := range rows {
		out[i] = r.person
	}
	return out
}

// foldKey returns a case- and diacritics-insensitive sort key: the string is
// NFD-decomposed, combining marks dropped, then lowercased ("Émile" →
// "emile"). Letters that are not accented forms of a base letter (Ø, Ł, Æ,
// Đ, Þ, ß — they have no decomposition) keep their own place, matching the
// linguistic notion of a "distinct letter". The web UI folds its search
// filter the same way (web/src/util.ts foldText).
func foldKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range norm.NFD.String(s) {
		if !unicode.Is(unicode.Mn, r) {
			b.WriteRune(r)
		}
	}
	return strings.ToLower(b.String())
}

// Get returns a person by name (case-insensitive), or nil. Get is a global
// view: it sees legacy and repo persons alike (a name held in both scopes
// resolves to one of them), while the mutating methods are scoped. The
// returned pointer refers to a deep copy: mutating it (including its Photos
// slice) never affects the stored record.
func (d *DB) Get(name string) *Person {
	d.mu.RLock()
	defer d.mu.RUnlock()
	p := d.findLocked(name)
	if p == nil {
		return nil
	}
	return copyPersonLocked(p)
}

func (d *DB) findLocked(name string) *Person {
	for _, p := range d.data.People {
		if strings.EqualFold(p.Name, name) {
			return p
		}
	}
	return nil
}

// GetLegacy returns a LEGACY person (RepoID "") by name
// (case-insensitive), or nil. It is the read-side counterpart of the
// legacy mutators: a repo person with the same name never matches (Get is
// the global view that sees both scopes). The returned pointer refers to a
// deep copy: mutating it (including its Photos slice) never affects the
// stored record.
func (d *DB) GetLegacy(name string) *Person {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, p := range d.data.People {
		if p.RepoID == "" && strings.EqualFold(p.Name, name) {
			return copyPersonLocked(p)
		}
	}
	return nil
}

// GetByID returns a person by ID, or nil. The returned pointer refers to a
// deep copy: mutating it (including its Photos slice) never affects the
// stored record.
func (d *DB) GetByID(id string) *Person {
	d.mu.RLock()
	defer d.mu.RUnlock()
	p := d.findByIDLocked(id)
	if p == nil {
		return nil
	}
	return copyPersonLocked(p)
}

func (d *DB) findByIDLocked(id string) *Person {
	for _, p := range d.data.People {
		if p.ID == id {
			return p
		}
	}
	return nil
}

// AddPhoto appends (or replaces, if the same path exists) a photo embedding
// for the named legacy person (RepoID ""), creating the person if needed,
// and persists the change.
func (d *DB) AddPhoto(name, relPath string, imgBytes []byte, embedding []float32) error {
	return d.addPhotoCore("", name, relPath, hashBytes(imgBytes), embedding)
}

// AddPhotoHashed is AddPhoto when the caller already knows the content hash.
func (d *DB) AddPhotoHashed(name, relPath, hash string, embedding []float32) error {
	return d.addPhotoCore("", name, relPath, hash, embedding)
}

// AddPhotoHashedForRepo appends (or replaces, if the same path exists) a
// photo embedding for the named person of repository repoID, creating the
// person (RepoID set, ID derived via NewPersonID) if needed. A legacy
// enrollment must never touch a repo person's record and vice versa, so an
// empty repoID is refused instead of silently creating an unassigned person
// through the repo path.
func (d *DB) AddPhotoHashedForRepo(repoID, name, relPath, hash string, embedding []float32) error {
	repoID = normRepoID(repoID)
	if repoID == "" {
		return errors.New("repo id is empty")
	}
	return d.addPhotoCore(repoID, name, relPath, hash, embedding)
}

func (d *DB) addPhotoCore(repoID, name, relPath, hash string, embedding []float32) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("person name is empty")
	}
	if relPath == "" {
		return errors.New("photo path is empty")
	}
	val := encodePhoto(hash, embedding)
	d.mu.Lock()
	defer d.mu.Unlock()
	// A repo-scoped write must address a repository that exists — checked
	// under d.mu, so a concurrent repo deletion cannot slip in between the
	// check and the write. Otherwise the person created below would point
	// at a repository no accessor ever sees (orphaned record + photo bucket).
	if repoID != "" && d.findRepoLocked(repoID) == nil {
		return fmt.Errorf("%w: %q", ErrRepoNotFound, repoID)
	}
	p := d.lookupPersonLocked(repoID, name)
	var person Person
	isNew := p == nil
	if isNew {
		id := newID(name)
		if repoID != "" {
			id = d.NewPersonID(repoID, name)
		}
		person = Person{ID: id, Name: name, RepoID: repoID}
		// Two different names can slugify to the same ID; in the bbolt
		// layout they would share one photo bucket, so refuse instead of
		// silently letting them corrupt each other's photos. The check is
		// global: photo buckets are keyed by ID across all repositories.
		if other := d.findByIDLocked(person.ID); other != nil {
			return fmt.Errorf("%w: %q (in use by %q)", ErrIDTaken, person.ID, other.Name)
		}
	} else {
		// Copy the stored record (name, repo, thumbnail fields, metadata)
		// rather than rebuilding it field-by-field: a rebuild here would
		// silently drop whatever the record gained since it was written
		// (person metadata, e.g.). Photos live in their own bucket, never
		// in the people record.
		person = *p
		person.Photos = nil
	}
	rec, err := json.Marshal(person)
	if err != nil {
		return err
	}
	id := []byte(person.ID)
	err = d.bdb.Update(func(tx *bolt.Tx) error {
		if isNew {
			if err := tx.Bucket(bktPeople).Put(id, rec); err != nil {
				return err
			}
		}
		sb, err := tx.Bucket(bktPhotos).CreateBucketIfNotExists(id)
		if err != nil {
			return err
		}
		return sb.Put([]byte(relPath), val)
	})
	if err != nil {
		return err
	}
	// The disk commit succeeded; now update the in-memory mirror.
	if isNew {
		p = &Person{ID: person.ID, Name: person.Name, RepoID: person.RepoID}
		d.data.People = append(d.data.People, p)
	}
	photo := Photo{Path: relPath, Hash: hash, Embedding: embedding}
	replaced := false
	for i := range p.Photos {
		if p.Photos[i].Path == relPath {
			p.Photos[i] = photo
			replaced = true
			break
		}
	}
	if !replaced {
		p.Photos = append(p.Photos, photo)
	}
	sort.Slice(p.Photos, func(i, j int) bool { return p.Photos[i].Path < p.Photos[j].Path })
	return nil
}

// PhotoHash returns the stored content hash for a legacy person's photo
// path, or "". Like the other legacy mutators it only sees legacy persons
// (RepoID "") — use PhotoHashInRepo for a person inside a repository.
func (d *DB) PhotoHash(name, relPath string) string {
	return d.photoHashCore("", name, relPath)
}

// PhotoHashInRepo returns the stored content hash for a person's photo path
// inside repository repoID, or "". Only persons belonging to repoID match;
// legacy persons are never seen through this accessor.
func (d *DB) PhotoHashInRepo(repoID, name, relPath string) string {
	repoID = normRepoID(repoID)
	if repoID == "" {
		return "" // repo-scoped accessors never touch legacy persons
	}
	return d.photoHashCore(repoID, name, relPath)
}

func (d *DB) photoHashCore(repoID, name, relPath string) string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	p := d.lookupPersonLocked(repoID, name)
	if p == nil {
		return ""
	}
	for _, ph := range p.Photos {
		if ph.Path == relPath {
			return ph.Hash
		}
	}
	return ""
}

// RemovePerson deletes a legacy person (by name, case-insensitive; only
// persons with RepoID "" match). Returns whether one existed. The person's
// face thumbnail sidecar, if any, is deleted too.
func (d *DB) RemovePerson(name string) (bool, error) {
	return d.removePersonCore("", name)
}

// RemovePersonInRepo deletes a person of repository repoID (by name,
// case-insensitive), together with their thumbnail sidecar. Returns whether
// one existed.
func (d *DB) RemovePersonInRepo(repoID, name string) (bool, error) {
	repoID = normRepoID(repoID)
	if repoID == "" {
		return false, nil // repo-scoped accessors never touch legacy persons
	}
	return d.removePersonCore(repoID, name)
}

func (d *DB) removePersonCore(repoID, name string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	idx, p := d.indexPersonLocked(repoID, name)
	if p == nil {
		return false, nil
	}
	id := []byte(p.ID)
	err := d.bdb.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket(bktPeople).Delete(id); err != nil {
			return err
		}
		if err := tx.Bucket(bktPhotos).DeleteBucket(id); err != nil && !errors.Is(err, boltErr.ErrBucketNotFound) {
			return err
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	thumb := p.Thumb
	d.data.People = append(d.data.People[:idx], d.data.People[idx+1:]...)
	if thumb != "" {
		_ = os.Remove(filepath.Join(d.ThumbDir(), thumb)) // best-effort
	}
	return true, nil
}

// SetMeta replaces the optional metadata of the named legacy person
// (RepoID "", matched case-insensitively). A meta with no content at all is
// stored as nil so records stay clean. The record copy pattern matters
// here: the persisted record must carry everything the mirror entry has
// (thumbnails, metadata), not just the fields this method touches. Returns
// the updated person (deep copy). Errors: ErrPersonNotFound, or a wrapped
// persistence failure.
//
// Field validation (ranges, URL schemes, sizes) happens in the API layer;
// the store is deliberately permissive.
func (d *DB) SetMeta(name string, m *PersonMeta) (*Person, error) {
	return d.setMetaCore("", name, m)
}

// SetMetaInRepo replaces the optional metadata of a person inside repository
// repoID (matched case-insensitively). Behavior matches SetMeta, scoped to
// the repo's persons. Errors: ErrPersonNotFound, or a wrapped persistence
// failure.
func (d *DB) SetMetaInRepo(repoID, name string, m *PersonMeta) (*Person, error) {
	repoID = normRepoID(repoID)
	if repoID == "" {
		return nil, ErrPersonNotFound // repo-scoped accessors never touch legacy persons
	}
	return d.setMetaCore(repoID, name, m)
}

func (d *DB) setMetaCore(repoID, name string, m *PersonMeta) (*Person, error) {
	m = cloneMeta(m)
	if m.IsEmpty() {
		m = nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.lookupPersonLocked(repoID, name)
	if p == nil {
		return nil, ErrPersonNotFound
	}
	rec := *p
	rec.Meta, rec.Photos = m, nil
	if err := d.putPersonLocked(rec); err != nil {
		return nil, err
	}
	// Disk commit succeeded; update the in-memory mirror.
	p.Meta = m
	return copyPersonLocked(p), nil
}

// ThumbDir returns the sidecar directory holding face thumbnails, located
// next to the database file (data/thumbs for a DB at data/faces.db).
func (d *DB) ThumbDir() string {
	return filepath.Join(filepath.Dir(d.path), "thumbs")
}

// RenamePerson renames a legacy person (RepoID ""; oldName matched
// case-insensitively) and re-derives their ID from the new name, keeping
// every derived artifact consistent: the thumbnail sidecar file is renamed
// <newID>.jpg and the person record (with its whole photo set) moves to the
// new ID inside one bbolt transaction. Photo paths and ThumbSrc are
// folder-relative basenames, so they are unaffected by a rename. Returns
// the updated person (deep copy).
//
// Errors: ErrPersonNotFound, ErrNameTaken (another legacy person already
// uses the new name, or the derived ID), or a wrapped filesystem/
// persistence failure.
func (d *DB) RenamePerson(oldName, newName string) (*Person, error) {
	return d.renamePersonCore("", oldName, newName)
}

// RenamePersonInRepo renames a person of repository repoID (oldName matched
// case-insensitively) and re-derives their ID from the new name, keeping
// every derived artifact consistent: the thumbnail sidecar file is renamed
// <newID>.jpg and the person record (with its whole photo set) moves to the
// new ID inside one bbolt transaction. Name uniqueness is scoped to the
// repository — the same name may exist in another repo or in the legacy
// set — while the derived ID is still checked globally, because bbolt keys
// photo buckets by ID across all repositories. Photo paths and ThumbSrc are
// folder-relative basenames, so they are unaffected. Returns the updated
// person (deep copy).
//
// Errors: ErrPersonNotFound, ErrNameTaken, or a wrapped filesystem /
// persistence failure.
func (d *DB) RenamePersonInRepo(repoID, oldName, newName string) (*Person, error) {
	repoID = normRepoID(repoID)
	if repoID == "" {
		return nil, ErrPersonNotFound // repo-scoped accessors never touch legacy persons
	}
	return d.renamePersonCore(repoID, oldName, newName)
}

func (d *DB) renamePersonCore(repoID, oldName, newName string) (*Person, error) {
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return nil, errors.New("person name is empty")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.lookupPersonLocked(repoID, oldName)
	if p == nil {
		return nil, ErrPersonNotFound
	}
	id := newID(newName)
	if repoID != "" {
		id = d.NewPersonID(repoID, newName)
	}
	for _, cand := range d.data.People {
		if cand == p {
			continue
		}
		// Names are unique within a scope (a repo person and a legacy
		// person may share a name); the derived ID is unique globally,
		// because bbolt keys photo buckets by ID across all repositories.
		if cand.ID == id || (cand.RepoID == p.RepoID && strings.EqualFold(cand.Name, newName)) {
			return nil, fmt.Errorf("%w: %q", ErrNameTaken, newName)
		}
	}
	// Move the thumbnail sidecar with the ID change (a case-only rename
	// keeps the ID, so nothing to do there). If the transaction below fails,
	// the move is undone best-effort so disk and DB stay consistent.
	thumb, thumbSrc := p.Thumb, p.ThumbSrc
	thumbMoved := false
	if id != p.ID && thumb != "" {
		oldThumb := filepath.Join(d.ThumbDir(), thumb)
		if _, err := os.Stat(oldThumb); err == nil {
			if err := os.MkdirAll(d.ThumbDir(), 0o755); err != nil {
				return nil, fmt.Errorf("create thumbnail dir: %w", err)
			}
			if err := os.Rename(oldThumb, filepath.Join(d.ThumbDir(), id+".jpg")); err != nil {
				return nil, fmt.Errorf("rename thumbnail: %w", err)
			}
			thumb, thumbMoved = id+".jpg", true
		} else {
			// Sidecar already gone: clear the stale record so the next
			// rescan backfills a thumbnail under the new ID.
			thumb, thumbSrc = "", ""
		}
	}
	// The new record copies the old one (keeping metadata) with the identity
	// and thumbnail fields updated; photos stay in their own bucket.
	record := *p
	record.ID, record.Name, record.Thumb, record.ThumbSrc = id, newName, thumb, thumbSrc
	record.Photos = nil
	rec, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	newIDb, oldIDb := []byte(id), []byte(p.ID)
	err = d.bdb.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket(bktPeople).Put(newIDb, rec); err != nil {
			return err
		}
		phb := tx.Bucket(bktPhotos)
		if id != p.ID {
			// Move the photo bucket to the new ID (bbolt has no bucket
			// rename; copy within the same transaction, then drop the old).
			if old := phb.Bucket(oldIDb); old != nil {
				sb, err := phb.CreateBucketIfNotExists(newIDb)
				if err != nil {
					return err
				}
				c := old.Cursor()
				for k, v := c.First(); k != nil; k, v = c.Next() {
					if err := sb.Put(k, v); err != nil {
						return err
					}
				}
				if err := phb.DeleteBucket(oldIDb); err != nil {
					return err
				}
			}
			if err := tx.Bucket(bktPeople).Delete(oldIDb); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		// The sidecar already moved to <newID>.jpg; move it back best-effort
		// so a failed transaction doesn't leave it under the new ID.
		if thumbMoved {
			_ = os.Rename(filepath.Join(d.ThumbDir(), thumb), filepath.Join(d.ThumbDir(), p.Thumb))
		}
		return nil, err
	}
	p.ID, p.Name, p.Thumb, p.ThumbSrc = id, newName, thumb, thumbSrc
	return copyPersonLocked(p), nil
}

// SetThumbnail stores jpg as the person's face thumbnail sidecar
// (<personID>.jpg under ThumbDir) and records the file name on the person
// along with the enrolled photo path it was generated from (srcPhotoPath).
// Any previous thumbnail is replaced; enrollment callers pass a photo only
// when the person has none (first-wins), while the API's thumbnail-chooser
// calls it explicitly to re-select.
func (d *DB) SetThumbnail(personID string, jpg []byte, srcPhotoPath string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.findByIDLocked(personID)
	if p == nil {
		return fmt.Errorf("person %q not found", personID)
	}
	dir := d.ThumbDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create thumbnail dir: %w", err)
	}
	fileName := personID + ".jpg"
	if err := os.WriteFile(filepath.Join(dir, fileName), jpg, 0o644); err != nil {
		return fmt.Errorf("write thumbnail: %w", err)
	}
	// Copy the stored record (metadata included) and update the thumbnail
	// fields; photos live in their own bucket.
	rec := *p
	rec.Thumb, rec.ThumbSrc, rec.Photos = fileName, srcPhotoPath, nil
	if err := d.putPersonLocked(rec); err != nil {
		return err
	}
	p.Thumb = fileName
	p.ThumbSrc = srcPhotoPath
	return nil
}

// ThumbFile returns the full path of the person's recorded thumbnail, or ""
// when the person is unknown or has no thumbnail.
func (d *DB) ThumbFile(personID string) string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, p := range d.data.People {
		if p.ID == personID && p.Thumb != "" {
			return filepath.Join(d.ThumbDir(), p.Thumb)
		}
	}
	return ""
}

// ClearThumbnail removes the person's face thumbnail sidecar and clears the
// recorded Thumb/ThumbSrc fields. The sidecar file removal is best-effort.
// Used when the thumbnail's source photo is deleted from the person and no
// other photo can regenerate it.
func (d *DB) ClearThumbnail(personID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.findByIDLocked(personID)
	if p == nil {
		return fmt.Errorf("person id %q not found", personID)
	}
	if p.Thumb != "" {
		_ = os.Remove(filepath.Join(d.ThumbDir(), p.Thumb)) // best-effort
	}
	// Copy the stored record (metadata included) and clear the thumbnail
	// fields.
	rec := *p
	rec.Thumb, rec.ThumbSrc, rec.Photos = "", "", nil
	if err := d.putPersonLocked(rec); err != nil {
		return err
	}
	p.Thumb, p.ThumbSrc = "", ""
	return nil
}

// putPersonLocked persists one person's record (not its photos) to the
// people bucket. Callers hold mu.
func (d *DB) putPersonLocked(p Person) error {
	v, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return d.bdb.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bktPeople).Put([]byte(p.ID), v)
	})
}

// lookupPersonLocked finds the person a mutating call addresses: legacy
// calls (repoID "") match only legacy persons (RepoID ""), repo-scoped calls
// only persons of that repo — a legacy enrollment must never touch a repo
// person's record and vice versa. Names match case-insensitively.
func (d *DB) lookupPersonLocked(repoID, name string) *Person {
	idx, p := d.indexPersonLocked(repoID, name)
	if idx < 0 {
		return nil
	}
	return p
}

func (d *DB) indexPersonLocked(repoID, name string) (int, *Person) {
	for i, cand := range d.data.People {
		if cand.RepoID != repoID {
			continue
		}
		if strings.EqualFold(cand.Name, name) {
			return i, cand
		}
	}
	return -1, nil
}

// RemovePhoto deletes a single photo from a legacy person (RepoID "").
func (d *DB) RemovePhoto(name, relPath string) (bool, error) {
	return d.removePhotoCore("", name, relPath)
}

// RemovePhotoInRepo deletes a single photo from a person of repository
// repoID. Returns whether the photo existed.
func (d *DB) RemovePhotoInRepo(repoID, name, relPath string) (bool, error) {
	repoID = normRepoID(repoID)
	if repoID == "" {
		return false, nil // repo-scoped accessors never touch legacy persons
	}
	return d.removePhotoCore(repoID, name, relPath)
}

func (d *DB) removePhotoCore(repoID, name, relPath string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.lookupPersonLocked(repoID, name)
	if p == nil {
		return false, nil
	}
	idx := -1
	for i, ph := range p.Photos {
		if ph.Path == relPath {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false, nil
	}
	err := d.bdb.Update(func(tx *bolt.Tx) error {
		if sb := tx.Bucket(bktPhotos).Bucket([]byte(p.ID)); sb != nil {
			return sb.Delete([]byte(relPath))
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	p.Photos = append(p.Photos[:idx], p.Photos[idx+1:]...)
	return true, nil
}

// encodePhoto packs a photo record as uvarint(hashLen) + hash bytes +
// uvarint(dim) + dim little-endian float32 values (2 KB for a 512-d
// embedding, versus ~22 KB as JSON text).
func encodePhoto(hash string, emb []float32) []byte {
	buf := make([]byte, 0, 2*binary.MaxVarintLen32+len(hash)+4*len(emb))
	buf = binary.AppendUvarint(buf, uint64(len(hash)))
	buf = append(buf, hash...)
	buf = binary.AppendUvarint(buf, uint64(len(emb)))
	var scratch [4]byte
	for _, f := range emb {
		binary.LittleEndian.PutUint32(scratch[:], math.Float32bits(f))
		buf = append(buf, scratch[:]...)
	}
	return buf
}

// decodePhoto is the inverse of encodePhoto. It validates that the declared
// embedding length matches the record, so a truncated or corrupt value fails
// loudly instead of yielding garbage embeddings.
func decodePhoto(b []byte) (hash string, emb []float32, err error) {
	hl, n := binary.Uvarint(b)
	if n <= 0 {
		return "", nil, fmt.Errorf("bad hash length prefix")
	}
	b = b[n:]
	if uint64(len(b)) < hl {
		return "", nil, fmt.Errorf("hash truncated")
	}
	hash = string(b[:hl])
	b = b[hl:]
	dim, n := binary.Uvarint(b)
	if n <= 0 {
		return "", nil, fmt.Errorf("bad embedding length prefix")
	}
	b = b[n:]
	if uint64(len(b)) != dim*4 {
		return "", nil, fmt.Errorf("embedding size mismatch: header says %d floats, %d bytes left", dim, len(b))
	}
	emb = make([]float32, dim)
	for i := range emb {
		emb[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return hash, emb, nil
}

func float64Bytes(f float64) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, math.Float64bits(f))
	return b
}

func float64FromBytes(b []byte) float64 {
	return math.Float64frombits(binary.LittleEndian.Uint64(b))
}

// hashBytes returns the sha1 hex of b.
func hashBytes(b []byte) string {
	sum := sha1.Sum(b)
	return hex.EncodeToString(sum[:])
}

// HashBytes is exported for enrollment code that needs the same hash scheme.
func HashBytes(b []byte) string { return hashBytes(b) }

// newID derives a stable, filesystem-safe ID from a name.
func newID(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	var sb strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			sb.WriteRune(r)
		case r == ' ' || r == '_' || r == '-':
			sb.WriteRune('-')
		}
	}
	id := sb.String()
	id = strings.Trim(id, "-")
	if id == "" {
		sum := sha1.Sum([]byte(name))
		id = "p-" + hex.EncodeToString(sum[:])[:8]
	}
	return id
}
