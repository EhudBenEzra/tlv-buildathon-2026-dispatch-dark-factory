package engine

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"sync"

	"dispatch/internal/model"
)

// CourierSeed is a courier in the body of a reset.
type CourierSeed struct {
	ID       string
	Location model.Location
	Token    string
	Capacity int          // 0 when the body names none, which means one
	Shift    *model.Shift // nil when the body names none
}

// ResetBody is the body of POST /_test/reset after type validation.
type ResetBody struct {
	Restaurants []model.Restaurant
	Traffic     []model.Rate // nil when the body names no table
	Couriers    []CourierSeed
	Customers   []model.Customer
	OpsToken    string
}

// Reset replaces all state.
func (e *Engine) Reset(body ResetBody) Response {
	snap, fail := resetSnapshot(body)
	if fail != nil {
		return ErrorResponse(fail)
	}
	return e.replace(snap)
}

func resetSnapshot(body ResetBody) (*snapshot, *Error) {
	tokens := map[string]bool{}
	claim := func(token string) bool {
		if token == "" || tokens[token] {
			return false
		}
		tokens[token] = true
		return true
	}
	unique := func() func(string) bool {
		seen := map[string]bool{}
		return func(id string) bool {
			if id == "" || seen[id] {
				return false
			}
			seen[id] = true
			return true
		}
	}
	badID := Invalid("ids must be unique non-empty strings")
	badToken := Invalid("tokens must be unique non-empty strings")

	snap := &snapshot{
		Restaurants: slices.Clone(body.Restaurants),
		Customers:   slices.Clone(body.Customers),
		OpsToken:    body.OpsToken,
	}
	if !claim(body.OpsToken) {
		return nil, badToken
	}
	traffic, err := model.NewTraffic(body.Traffic)
	if err != nil {
		return nil, Invalid(err.Error())
	}
	snap.Traffic = traffic.Table()
	restaurantID, courierID, customerID := unique(), unique(), unique()
	for _, r := range body.Restaurants {
		if !restaurantID(r.ID) {
			return nil, badID
		}
		if !validLocation(r.Location) || r.PrepSeconds < 0 || r.PrepSeconds > model.MaxTime {
			return nil, Invalid("restaurant out of range")
		}
	}
	for _, c := range body.Couriers {
		if !courierID(c.ID) {
			return nil, badID
		}
		if !claim(c.Token) {
			return nil, badToken
		}
		if !validLocation(c.Location) {
			return nil, Invalid("courier location out of range")
		}
		capacity := c.Capacity
		if capacity == 0 {
			capacity = model.MinCapacity
		}
		if capacity < model.MinCapacity || capacity > model.MaxCapacity {
			return nil, Invalid("capacity out of range")
		}
		if !validShift(c.Shift) {
			return nil, Invalid("a shift needs 0 <= start < end")
		}
		snap.Couriers = append(snap.Couriers, model.Courier{
			ID: c.ID, Token: c.Token, Capacity: capacity, Location: c.Location, Shift: c.Shift,
		})
	}
	for _, c := range body.Customers {
		if !customerID(c.ID) {
			return nil, badID
		}
		if !claim(c.Token) {
			return nil, badToken
		}
	}
	sort.Slice(snap.Couriers, func(i, j int) bool { return snap.Couriers[i].ID < snap.Couriers[j].ID })
	return snap, nil
}

// replace durably installs a snapshot as the whole state.
func (e *Engine) replace(snap *snapshot) Response {
	var frame []byte
	if e.journal != nil {
		var err error
		if frame, err = encodeFrame(frameSnapshot, snap); err != nil {
			return internalError("encode state", err)
		}
	}
	st, err := buildState(snap)
	if err != nil {
		return ErrorResponse(Invalid("inconsistent state: " + err.Error()))
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.journal != nil {
		if err := e.journal.Replace(frame); err != nil {
			return internalError("store state", err)
		}
	}
	e.install(st)
	return Response{Status: http.StatusNoContent}
}

func internalError(what string, err error) Response {
	log.Printf("engine: %s: %v", what, err)
	return ErrorResponse(&Error{http.StatusInternalServerError, "internal_error", "the request could not be completed"})
}

const (
	exportFormat  = "dispatch.state"
	exportVersion = 5
	// The documents of the earlier services, imported by upgrading.
	stage1Version = 2
	stage2Version = 3
	stage3Version = 4
	maxStateBytes = 1 << 30
)

// exportDocument wraps the state. The state travels as one opaque string, so that
// a client that re-serialises the JSON cannot alter it, and carries a digest so
// that a document this service did not produce is recognised.
type exportDocument struct {
	Format  string `json:"format"`
	Version int    `json:"version"`
	SHA256  string `json:"sha256"`
	State   string `json:"state"`
}

// digest binds the state to the format and version it is labelled with, so that a
// document cannot be passed off as one of another version. The stage 1 service
// wrote its documents before there was a second version to tell apart: their
// digest covers the format alone.
func digest(version int, data string) string {
	bound := exportFormat + "\n"
	if version != stage1Version {
		bound += strconv.Itoa(version) + "\n"
	}
	sum := sha256.Sum256([]byte(bound + data))
	return hex.EncodeToString(sum[:])
}

// exportCache is the latest export document made.
type exportCache struct {
	sync.Mutex
	response Response // zero until there is one
	version  uint64   // of the state it holds
	seq      uint64   // journal position it depends on
}

// Export handles GET /_test/export.
//
// Encoding the whole state takes tens of milliseconds of a processor, and many
// exports can be in flight at once. So one document is made at a time, and it
// answers every export it can: each that arrived while the state was no newer
// than the one it holds.
func (e *Engine) Export() Response {
	resp, seq := e.document(e.version.Load())
	e.wait(seq)
	return resp
}

// document returns the export of the state as it was at some moment from the one
// at which its version was oldest until now, and the journal position that the
// document depends on.
func (e *Engine) document(oldest uint64) (Response, uint64) {
	c := &e.exports
	c.Lock()
	defer c.Unlock()
	if c.response.Status != 0 && c.version >= oldest {
		return c.response, c.seq
	}
	// Only the copy needs the state's lock; encoding happens outside it.
	snap, version, seq := func() (*snapshot, uint64, uint64) {
		e.mu.RLock()
		defer e.mu.RUnlock()
		return e.st.snapshot(), e.version.Load(), e.seq()
	}()
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err == nil {
		err = json.NewEncoder(zw).Encode(snap)
	}
	if err == nil {
		err = zw.Close()
	}
	if err != nil {
		return internalError("encode export", err), seq
	}
	data := base64.StdEncoding.EncodeToString(buf.Bytes())
	c.response = jsonResponse(http.StatusOK, exportDocument{exportFormat, exportVersion, digest(exportVersion, data), data})
	c.version, c.seq = version, seq
	return c.response, seq
}

// Import handles POST /_test/import. fields is the parsed top level object of the
// document.
func (e *Engine) Import(fields map[string]any) Response {
	snap, err := decodeExport(fields)
	if err != nil {
		return ErrorResponse(Invalid("not a document produced by this service: " + err.Error()))
	}
	return e.replace(snap)
}

// versionNumber is the version a document is labelled with, if it is one this
// service reads.
func versionNumber(label string) (int, bool) {
	for _, v := range []int{stage1Version, stage2Version, stage3Version, exportVersion} {
		if label == strconv.Itoa(v) {
			return v, true
		}
	}
	return 0, false
}

func decodeExport(fields map[string]any) (*snapshot, error) {
	format, _ := fields["format"].(string)
	label, _ := fields["version"].(json.Number)
	sum, _ := fields["sha256"].(string)
	data, _ := fields["state"].(string)
	version, known := versionNumber(label.String())
	if len(fields) != 4 || format != exportFormat || !known {
		return nil, errors.New("unrecognised envelope")
	}
	if sum != digest(version, data) {
		return nil, errors.New("digest mismatch")
	}
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return nil, errors.New("invalid encoding")
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, errors.New("invalid compression")
	}
	dec := json.NewDecoder(io.LimitReader(zr, maxStateBytes))
	dec.DisallowUnknownFields()
	// A document of an earlier stage is upgraded one stage at a time.
	var snap *snapshot
	switch version {
	case stage1Version:
		var old stage1Snapshot
		var second *stage2Snapshot
		if err = dec.Decode(&old); err == nil {
			if second, err = old.upgrade(); err == nil {
				snap = second.upgrade().upgrade()
			}
		}
	case stage2Version:
		var old stage2Snapshot
		if err = dec.Decode(&old); err == nil {
			snap = old.upgrade().upgrade()
		}
	case stage3Version:
		var old stage3Snapshot
		if err = dec.Decode(&old); err == nil {
			snap = old.upgrade()
		}
	default:
		snap = &snapshot{}
		err = dec.Decode(snap)
	}
	if err != nil {
		return nil, errors.New("invalid state")
	}
	if _, err := io.Copy(io.Discard, zr); err != nil {
		return nil, errors.New("corrupt compression")
	}
	return snap, nil
}
