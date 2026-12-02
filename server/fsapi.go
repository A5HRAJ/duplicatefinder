package main

// File mutations are delegated to DSM's File Station Web API: moves,
// renames, folder creation, deletes and the CSV upload all execute inside
// File Station with the requesting administrator's own DSM session — so
// they behave exactly like File Station itself, Synology-private metadata
// (the real Created Date, ACL handling, instant btrfs fastcopy) included.
// The daemon keeps only read-side work native: scanning, hashing, and the
// safety vetting that decides whether a mutation may happen at all.

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// dsmBaseHeader carries the local DSM base URL (scheme://127.0.0.1:port),
// derived by the CGI shim from its own environment — the same server the
// user's session is valid against.
const dsmBaseHeader = "X-DupFinder-DSM"

// fsSession is the caller's DSM session as forwarded through api.cgi: the
// browser's cookie and SynoToken ride the proxied request untouched. Every
// File Station call acts as that logged-in administrator, with their
// permissions, exactly as if they had used File Station directly.
type fsSession struct {
	base   string
	cookie string
	token  string

	// Share table for path mapping, fetched from list_share once per session
	// object and reused for the session's lifetime (a scan holds one session
	// for its whole run, and fetchCrtimes maps millions of paths through it).
	// sync.Once so the concurrent crtime workers cannot race the fetch.
	shareOnce sync.Once
	shareTab  []shareEntry
	shareErr  error

	// track journals the entry a move request is working on (journal.go);
	// nil outside a move.
	track *fileTrack
}

// shareEntry is one share's mapping row: File Station name, real path, and
// the real path's symlink-resolved form (matched against canonical paths,
// which arrive resolved).
type shareEntry struct {
	name     string
	real     string
	resolved string
}

// shareTable returns the session's share mapping, fetching it on first use.
func (s *fsSession) shareTable() ([]shareEntry, error) {
	s.shareOnce.Do(func() {
		var data struct {
			Shares []struct {
				Name       string `json:"name"`
				Additional struct {
					RealPath string `json:"real_path"`
				} `json:"additional"`
			} `json:"shares"`
		}
		s.shareErr = s.call("SYNO.FileStation.List", "list_share", url.Values{
			"additional": {jsonArr("real_path")},
			"limit":      {"0"},
		}, &data)
		if s.shareErr != nil {
			return
		}
		for _, sh := range data.Shares {
			if sh.Name == "" || sh.Additional.RealPath == "" {
				continue
			}
			e := shareEntry{name: sh.Name, real: filepath.Clean(sh.Additional.RealPath)}
			if rp, err := filepath.EvalSymlinks(e.real); err == nil && rp != e.real {
				e.resolved = rp
			}
			s.shareTab = append(s.shareTab, e)
		}
	})
	return s.shareTab, s.shareErr
}

// shareSpacePath converts a volume path (/volume1/Backups/x) to File
// Station's share-space form (/Backups/x) through the session's share table.
// The share NAME is what File Station addresses and it is not derivable from
// the path: external shares mount under a directory that differs from their
// name ("usbshare1" at /volumeUSB1/usbshare), so stripping the volume prefix
// would build a share path that does not exist.
// A volume root itself maps to no share and stays an error, which the
// volume-root refusals elsewhere rely on. Fails closed: no table, no path.
func (s *fsSession) shareSpacePath(p string) (string, error) {
	tab, err := s.shareTable()
	if err != nil {
		return "", err
	}
	p = filepath.Clean(p)
	for _, e := range tab {
		for _, root := range []string{e.real, e.resolved} {
			if root == "" {
				continue
			}
			if p == root {
				return "/" + e.name, nil
			}
			if strings.HasPrefix(p, root+"/") {
				return "/" + e.name + p[len(root):], nil
			}
		}
	}
	return "", fmt.Errorf("no shared-folder path for %s", p)
}

// fsSessionFrom extracts the forwarded DSM session from a proxied request.
// Without one (a raw daemon call outside DSM), scans and mutations are
// refused — the daemon token alone can neither scan nor move files. The
// dev-build env hook (devDSMBase) points the harness at the mock Web API;
// release builds accept the CGI-forwarded header only.
func fsSessionFrom(r *http.Request) (*fsSession, error) {
	base := r.Header.Get(dsmBaseHeader)
	if base == "" {
		base = devDSMBase() // dev builds only; "" in release
	}
	if base == "" {
		return nil, fmt.Errorf("an active DSM session is required")
	}
	return &fsSession{
		base:   strings.TrimSuffix(base, "/"),
		cookie: r.Header.Get("Cookie"),
		token:  r.Header.Get("X-Syno-Token"),
	}, nil
}

// fsHTTP talks only to the loopback DSM instance; its certificate is the
// self-signed one DSM serves locally, hence the verification skip.
var fsHTTP = &http.Client{
	Timeout:   10 * time.Minute,
	Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
}

// fsError is a File Station API failure: the top-level code plus any nested
// per-file codes. Live DSM wraps the specific cause inside the generic
// family code (a collision surfaces as 1001 with a nested 1003), so both
// levels matter.
type fsError struct {
	API    string
	Code   int
	Nested []int
}

func (e *fsError) Error() string {
	// The guide's common (session-level) error codes get a human answer —
	// these surface mid-operation when a DSM session times out or is
	// displaced, and "error 106" helps nobody.
	switch e.Code {
	case 105:
		return "your DSM account does not have permission for this File Station operation"
	case 106, 107, 119:
		return "your DSM session has expired — please sign in to DSM again"
	}
	code := strconv.Itoa(e.Code)
	for _, n := range e.Nested {
		code += "/" + strconv.Itoa(n)
	}
	api := strings.TrimPrefix(e.API, "SYNO.FileStation.")
	switch {
	case e.hasCode(416):
		return fmt.Sprintf("File Station %s failed: there is no space left at the destination (error %s)", api, code)
	case e.hasCode(415):
		return fmt.Sprintf("File Station %s failed: the destination's disk quota is used up (error %s)", api, code)
	}
	return fmt.Sprintf("File Station %s failed (error %s)", api, code)
}

func (e *fsError) hasCode(codes ...int) bool {
	for _, c := range codes {
		if e.Code == c {
			return true
		}
		for _, n := range e.Nested {
			if n == c {
				return true
			}
		}
	}
	return false
}

// isCollision reports whether the error is File Station's "a file with this
// name already exists" family — 1003 (no overwrite parameter given) and
// 1004 (file/folder name clash) — at either error level. With the overwrite
// parameter always omitted, these are the only possible outcomes of a name
// collision: nothing is ever overwritten or silently skipped.
func isCollision(err error) bool {
	var fe *fsError
	return errors.As(err, &fe) && fe.hasCode(1003, 1004)
}

// worthStaging additionally accepts the bare generic move-failure codes
// (1000/1001): live DSM sometimes reports a collision that way without
// nested detail. Retrying through the staging flow is harmless when the
// real cause is something else — the staging move fails with the genuine
// error, which is then reported.
func worthStaging(err error) bool {
	if isCollision(err) {
		return true
	}
	var fe *fsError
	return errors.As(err, &fe) && (fe.Code == 1000 || fe.Code == 1001)
}

// jsonArr encodes path-like parameters as a JSON array, the Web API's
// unambiguous list syntax — a comma inside a filename must not split it
// into two paths. jsonArr lives in bytesafe.go: it quotes names byte for
// byte, where the standard encoder would rewrite a non-UTF-8 name.

// ---------------------------------------------------------- API versions

type apiInfo struct {
	Min int `json:"minVersion"`
	Max int `json:"maxVersion"`
}

var (
	apiInfoMu    sync.Mutex
	apiInfoCache = map[string]map[string]apiInfo{} // base → api → info
)

// docMinVersions are the guide-documented minimum versions of the methods
// this client calls — the fallback when SYNO.API.Info discovery is
// unavailable, since version 1 would fail every call with error 104.
var docMinVersions = map[string]int{
	"SYNO.FileStation.CopyMove":       3,
	"SYNO.FileStation.Rename":         2,
	"SYNO.FileStation.CreateFolder":   2,
	"SYNO.FileStation.Delete":         2,
	"SYNO.FileStation.Upload":         2,
	"SYNO.FileStation.List":           2,
	"SYNO.FileStation.BackgroundTask": 3,
}

// version resolves the API version to call: SYNO.API.Info is queried once
// per DSM base and cached on success, so the client always speaks a version
// the installed DSM actually supports (they differ across DSM releases).
// A failed discovery is NOT cached — it retries on the next call — and the
// fallback is each method's documented minimum, never version 1.
func (s *fsSession) version(api string) int {
	apiInfoMu.Lock()
	info, ok := apiInfoCache[s.base]
	apiInfoMu.Unlock()
	if !ok {
		var data map[string]apiInfo
		p := url.Values{"query": {"SYNO.FileStation.CopyMove,SYNO.FileStation.Rename," +
			"SYNO.FileStation.CreateFolder,SYNO.FileStation.Delete,SYNO.FileStation.Upload," +
			"SYNO.FileStation.List,SYNO.FileStation.BackgroundTask"}}
		// The guide's guaranteed home for SYNO.API.Info is query.cgi (the
		// per-API entry.cgi dispatch is only documented for the APIs it
		// itself lists).
		if err := s.rawCallTo("/webapi/query.cgi", "SYNO.API.Info", 1, "query", p, &data); err == nil && len(data) > 0 {
			info = data
			apiInfoMu.Lock()
			apiInfoCache[s.base] = info
			apiInfoMu.Unlock()
		}
	}
	if ai, ok := info[api]; ok && ai.Max > 0 {
		return ai.Max
	}
	if min, ok := docMinVersions[api]; ok {
		return min
	}
	return 1
}

// ------------------------------------------------------------- transport

type fsEnvelope struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Err     struct {
		Code   int `json:"code"`
		Errors []struct {
			Code int    `json:"code"`
			Path string `json:"path"`
		} `json:"errors"`
	} `json:"error"`
}

func (s *fsSession) rawCall(api string, version int, method string, params url.Values, out any) error {
	return s.rawCallTo("/webapi/entry.cgi", api, version, method, params, out)
}

func (s *fsSession) rawCallTo(endpoint, api string, version int, method string, params url.Values, out any) error {
	v := url.Values{}
	for k, vals := range params {
		v[k] = vals
	}
	v.Set("api", api)
	v.Set("version", strconv.Itoa(version))
	v.Set("method", method)
	req, err := http.NewRequest("POST", s.base+endpoint, strings.NewReader(v.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.decorate(req)
	return s.do(req, api, out)
}

func (s *fsSession) call(api, method string, params url.Values, out any) error {
	return s.rawCall(api, s.version(api), method, params, out)
}

func (s *fsSession) decorate(req *http.Request) {
	if s.cookie != "" {
		req.Header.Set("Cookie", s.cookie)
	}
	if s.token != "" {
		req.Header.Set("X-SYNO-TOKEN", s.token)
	}
}

// fsReplyMax bounds how much of one File Station reply is read. A listing
// page of 500 entries whose paths are each near the 4 KiB limit runs to a
// few MiB, so the bound sits well above that. A reply past it is
// errReplyTooLarge, never a truncated reply read as garbage, so a caller
// that pages can ask for a smaller page.
var fsReplyMax int64 = 16 << 20

var errReplyTooLarge = errors.New("the reply from File Station was too large to read")

func (s *fsSession) do(req *http.Request, api string, out any) error {
	resp, err := fsHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach DSM: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, fsReplyMax+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > fsReplyMax {
		return errReplyTooLarge
	}
	// A name that is not UTF-8 comes back from DSM as the bytes it holds.
	// Escaped before decoding — JSON structure is ASCII, so every such byte
	// is inside a string — and restored below, so a path the daemon asked
	// about is answered under the path it asked with.
	body = []byte(escapeBytes(string(body)))
	var env fsEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("unexpected DSM response (%s)", resp.Status)
	}
	if !env.Success {
		fe := &fsError{API: api, Code: env.Err.Code}
		for _, n := range env.Err.Errors {
			fe.Nested = append(fe.Nested, n.Code)
		}
		return fe
	}
	if out != nil && len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return err
		}
		rewriteInPlace(out, unescapeBytes)
	}
	return nil
}

// ------------------------------------------------------------ operations

// copyMoveOnce moves one path into destShare (start + poll to completion).
// The overwrite parameter is deliberately never sent: a name collision
// fails with 1003/1004 instead of overwriting or skipping.
func (s *fsSession) copyMoveOnce(srcShare, destShare string) error {
	return s.copyMoveTask(srcShare, destShare, true)
}

// copyOnce COPIES one path into destShare, leaving the source in place —
// measured on DSM 7.4 across volumes: the copy keeps the file's modified
// time, and a folder's hidden .DS_Store travels with it. Same polling and
// same never-overwrite rule as copyMoveOnce.
func (s *fsSession) copyOnce(srcShare, destShare string) error {
	return s.copyMoveTask(srcShare, destShare, false)
}

func (s *fsSession) copyMoveTask(srcShare, destShare string, removeSrc bool) error {
	var started struct {
		TaskID string `json:"taskid"`
	}
	// dest_folder_path is documented as a singular String (unlike path);
	// send it JSON-quoted, matching the guide's own example.
	destJSON := []byte(jsonQuote(destShare))
	startedAt := time.Now()
	err := s.call("SYNO.FileStation.CopyMove", "start", url.Values{
		"path":              {jsonArr(srcShare)},
		"dest_folder_path":  {string(destJSON)},
		"remove_src":        {strconv.FormatBool(removeSrc)},
		"accurate_progress": {"false"},
	}, &started)
	if err != nil {
		if !moveOutcomeUnknown(err) {
			return err
		}
		// The answer to the start was lost, and DSM may have accepted the task
		// all the same — a copy to another volume then runs for as long as the
		// data takes, with the source in place until the very end, so nothing
		// on disk can tell "running" from "never started". File Station's own
		// task list can: a task for this exact source and destination is
		// adopted and followed like one this call started.
		id, listed := s.findCopyMoveTask(srcShare, destShare, removeSrc, startedAt)
		switch {
		case id != "":
			started.TaskID = id
		case listed:
			return notStartedError{err}
		default:
			return err
		}
	}
	// Polled until File Station answers "finished" or stops answering. There
	// is deliberately no deadline: a move across volumes or onto a slow
	// external disk takes as long as it takes, and a daemon that gave up early
	// would release the scan/move exclusion while File Station was still
	// moving files, and report as failed a move that then completed. A task
	// DSM never finishes holds this request until the package is restarted,
	// which is visible in the app's move progress and, hourly, in the log.
	//
	// A poll that gets NO answer is not the task's answer. DSM's web server
	// drops the odd request under load (a 502 page, a closed connection) while
	// File Station carries on moving, and abandoning the poll there reported a
	// failure for a file that then arrived anyway — unverified, its row still
	// listed, never recorded as a copy this app moved. So the poll keeps
	// asking through statusGiveUp of silence, and only then reports the lost
	// answer (which moveViaFS settles by looking where the file is).
	delay := 200 * time.Millisecond
	nextLog := time.Hour
	var silentSince time.Time
	for {
		var st struct {
			Finished bool `json:"finished"`
		}
		err := s.call("SYNO.FileStation.CopyMove", "status",
			url.Values{"taskid": {started.TaskID}}, &st)
		if err != nil && moveOutcomeUnknown(err) {
			if silentSince.IsZero() {
				silentSince = time.Now()
			}
			if time.Since(silentSince) < statusGiveUp {
				time.Sleep(delay)
				if delay < 2*time.Second {
					delay *= 2
				}
				continue
			}
		}
		if err != nil {
			return err // task failure surfaces here with its error code
		}
		silentSince = time.Time{}
		if st.Finished {
			return nil
		}
		if waited := time.Since(startedAt); waited >= nextLog {
			log.Printf("move of %s still running in File Station after %s", srcShare, waited.Round(time.Minute))
			nextLog += time.Hour
		}
		time.Sleep(delay)
		if delay < 2*time.Second {
			delay *= 2
		}
	}
}

// notStartedError is a start whose answer was lost while File Station's task
// list, read afterwards, holds no such task: nothing was started, which is an
// answer — moveOutcomeUnknown is false for it.
type notStartedError struct{ cause error }

func (e notStartedError) Error() string { return e.cause.Error() }

// findCopyMoveTask looks in File Station's background task list for the
// CopyMove task a start whose answer was lost would have created: this source,
// this destination folder, this remove_src, begun no earlier than since. An
// unfinished match wins over a finished one (newest first among each);
// a finished match is still returned, so its status poll reports how it
// ended. listed reports that the list was read, so an empty id then means
// no such task exists.
func (s *fsSession) findCopyMoveTask(srcShare, destShare string, removeSrc bool, since time.Time) (id string, listed bool) {
	var data struct {
		Tasks []struct {
			API      string          `json:"api"`
			TaskID   string          `json:"taskid"`
			Finished bool            `json:"finished"`
			Crtime   int64           `json:"crtime"`
			Params   json.RawMessage `json:"params"`
		} `json:"tasks"`
	}
	if err := s.call("SYNO.FileStation.BackgroundTask", "list", url.Values{
		"offset": {"0"},
		"limit":  {"0"},
	}, &data); err != nil {
		return "", false
	}
	// The DSM clock and the daemon's are one clock; the slack covers the
	// whole-second resolution of crtime.
	floor := since.Add(-2 * time.Second).Unix()
	var best string
	var bestCr int64
	bestOpen := false
	for _, t := range data.Tasks {
		if t.API != "SYNO.FileStation.CopyMove" || t.TaskID == "" {
			continue
		}
		if t.Crtime != 0 && t.Crtime < floor {
			continue
		}
		// A finished task with no creation time cannot be told apart from an
		// earlier move of the same file, so only a running one is trusted.
		if t.Crtime == 0 && t.Finished {
			continue
		}
		if !taskParamsMatch(t.Params, srcShare, destShare, removeSrc) {
			continue
		}
		open := !t.Finished
		if best == "" || (open && !bestOpen) || (open == bestOpen && t.Crtime > bestCr) {
			best, bestCr, bestOpen = t.TaskID, t.Crtime, open
		}
	}
	return best, true
}

// taskParamsMatch reports whether a background task's echoed start
// parameters name exactly this one source, this destination folder and this
// remove_src. DSM echoes the request back as it parsed it, so each field is
// read in any of the forms it could have kept: a path list as an array or as
// the JSON text that was sent, a flag as a boolean or as its text.
func taskParamsMatch(raw json.RawMessage, srcShare, destShare string, removeSrc bool) bool {
	var p map[string]json.RawMessage
	if json.Unmarshal(raw, &p) != nil {
		return false
	}
	text := func(v json.RawMessage) (string, bool) {
		var s string
		if json.Unmarshal(v, &s) != nil {
			return "", false
		}
		return s, true
	}
	list := func(v json.RawMessage) []string {
		var arr []string
		if json.Unmarshal(v, &arr) == nil {
			return arr
		}
		if s, ok := text(v); ok {
			if json.Unmarshal([]byte(s), &arr) == nil {
				return arr
			}
			if inner, ok := text(json.RawMessage(s)); ok {
				return []string{inner} // sent JSON-quoted, kept as that text
			}
			return []string{s}
		}
		return nil
	}
	paths := list(p["path"])
	if len(paths) != 1 || paths[0] != srcShare {
		return false
	}
	dests := list(p["dest_folder_path"])
	if len(dests) != 1 || dests[0] != destShare {
		return false
	}
	var flag bool
	if json.Unmarshal(p["remove_src"], &flag) != nil {
		s, ok := text(p["remove_src"])
		if !ok {
			return false
		}
		flag = s == "true"
	}
	return flag == removeSrc
}

func (s *fsSession) rename(pathShare, newName string) error {
	return s.call("SYNO.FileStation.Rename", "rename", url.Values{
		"path": {jsonArr(pathShare)},
		"name": {jsonArr(newName)},
	}, nil)
}

func (s *fsSession) createFolder(parentShare, name string, forceParent bool) error {
	return s.call("SYNO.FileStation.CreateFolder", "create", url.Values{
		"folder_path":  {jsonArr(parentShare)},
		"name":         {jsonArr(name)},
		"force_parent": {strconv.FormatBool(forceParent)},
	}, nil)
}

// removeEmptyFolder deletes a share-space folder ONLY if it holds nothing.
// Every folder this package removes this way is one it created itself — a
// staging folder or a batch folder — and is expected to be empty by then.
// recursive=false makes DSM refuse a folder that is not, so a file still
// inside — one File Station reported moved but left behind, or one another
// writer put there a moment ago — can never be deleted with it. A refusal
// leaves the folder in place, visible. On a single FILE the same call
// deletes the file (measured on DSM 7.4), which is how removeFile uses it.
func (s *fsSession) removeEmptyFolder(pathShare string) error {
	// The blocking variant: fine for a single empty folder or one file.
	return s.call("SYNO.FileStation.Delete", "delete", url.Values{
		"path":      {jsonArr(pathShare)},
		"recursive": {"false"},
	}, nil)
}

// removeFile deletes one file the package proved spare (cutShortCopy). The
// call is recursive=false, so had a folder taken the name meanwhile, DSM
// would refuse it unless it is empty.
func (s *fsSession) removeFile(pathShare string) error {
	return s.removeEmptyFolder(pathShare)
}

// removeTree deletes a share-space folder AND EVERYTHING IN IT. It exists
// for exactly two callers in transit.go, and both have proven, just before
// calling, that nothing irreplaceable is inside: a staging folder holding
// nothing but a copy whose original is confirmed still in place, and an
// original folder that was renamed out of everyone's reach and re-checked
// entry by entry against a copy already verified at the destination. Every
// other removal in this package is recursive=false. Run as a task and polled
// like a move, because a folder holding thousands of entries outlasts one
// request.
func (s *fsSession) removeTree(pathShare string) error {
	var started struct {
		TaskID string `json:"taskid"`
	}
	if err := s.call("SYNO.FileStation.Delete", "start", url.Values{
		"path":              {jsonArr(pathShare)},
		"recursive":         {"true"},
		"accurate_progress": {"false"},
	}, &started); err != nil {
		return err
	}
	delay := 200 * time.Millisecond
	var silentSince time.Time
	for {
		var st struct {
			Finished bool `json:"finished"`
		}
		err := s.call("SYNO.FileStation.Delete", "status",
			url.Values{"taskid": {started.TaskID}}, &st)
		if err != nil && moveOutcomeUnknown(err) {
			if silentSince.IsZero() {
				silentSince = time.Now()
			}
			if time.Since(silentSince) < statusGiveUp {
				time.Sleep(delay)
				if delay < 2*time.Second {
					delay *= 2
				}
				continue
			}
		}
		if err != nil {
			return err
		}
		silentSince = time.Time{}
		if st.Finished {
			return nil
		}
		time.Sleep(delay)
		if delay < 2*time.Second {
			delay *= 2
		}
	}
}

// upload writes content as a new file in destShare. Like the moves, the
// overwrite parameter is never sent, so an existing name fails (1805)
// rather than being overwritten.
func (s *fsSession) upload(destShare, filename string, content []byte) error {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	api := "SYNO.FileStation.Upload"
	w.WriteField("api", api)
	w.WriteField("version", strconv.Itoa(s.version(api)))
	w.WriteField("method", "upload")
	w.WriteField("path", destShare)
	w.WriteField("create_parents", "false")
	fw, err := w.CreateFormFile("file", filename)
	if err != nil {
		return err
	}
	if _, err := fw.Write(content); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	req, err := http.NewRequest("POST", s.base+"/webapi/entry.cgi", &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	s.decorate(req)
	return s.do(req, api, nil)
}

// isUploadCollision is upload's flavor of "name already exists" (1805).
func isUploadCollision(err error) bool {
	var fe *fsError
	return errors.As(err, &fe) && fe.Code == 1805
}

// --------------------------------------------------------- move workflow

// parkedError says a move ended with the file inside the destination's
// staging folder: the SOURCE IS GONE — the risky transit has already
// happened — and the only copy sits at tmpShare/name. Typed so execMoveFS
// can verify the parked copy and prune the row like any moved file; the
// message keeps the exact wording the plain errors carried.
type parkedError struct {
	tmpShare string
	name     string
	cause    error
}

func (e parkedError) Error() string {
	return fmt.Sprintf("%v — the file is parked in %s", e.cause, e.tmpShare)
}

// statusGiveUp is how long copyMoveOnce keeps polling a task whose progress
// requests get no answer at all before it reports the answer lost. A
// variable only so the tests can shorten it.
var statusGiveUp = 2 * time.Minute

// nameClaimTries bounds every probe-then-claim loop over File Station's
// " (n)" names (moveViaFS's final hop, allocBatchFolder): a name that keeps
// being taken between the probe and the claim is another writer winning a
// race, and after this many rounds it is reported rather than spun on.
const nameClaimTries = 25

// moveOutcomeUnknown reports that an error carries NO answer from File
// Station (connection dropped, reply mangled): the operation may well have
// completed. A coded fsError is the opposite — DSM answered, the state is
// known. The distinction decides whether it is safe to delete a staging
// folder or claim a file's location without probing first.
func moveOutcomeUnknown(err error) bool {
	var fe *fsError
	var ns notStartedError
	return !errors.As(err, &fe) && !errors.As(err, &ns)
}

// unsettledError is a move whose outcome nobody can state: File Station's
// answer was lost, its task list could not say whether the move is running,
// and the source was still in place after the wait. The entry may yet arrive
// at the destination — a long copy to another volume ends exactly so — so
// the caller treats where it would land as somewhere this app put a copy,
// and the row stays listed, the source still being where it was.
type unsettledError struct{ dest string }

func (e unsettledError) Error() string {
	return "File Station's answer was lost and it could not say whether the move is still running — the file may still arrive in " + e.dest + ". It is treated as a copy this app moved, so any copy left behind stays protected; check both places before deleting anything"
}

// moveViaFS executes one vetted move through File Station: srcShare into
// outShare (share-space paths). The app's " (n)" collision naming is
// preserved by staging: on a collision the file is first moved into a fresh
// temp folder inside the destination (no collision possible), renamed to
// the next free name per File Station's own listing, then moved into place
// — retrying the (instant, same-folder) final hop if another process grabs
// the name. Every call omits the overwrite parameter, so no sequence of
// races can overwrite an existing file. Failures after staging leave the
// file parked inside the destination's temp folder — visible, intact, and
// reported by path.
//
// On success it returns the name the entry finally landed under — the
// original base name, or the " (n)" variant a collision forced — which is
// what lets the caller find the moved file again, e.g. to read it back for
// verification. want is the identity the scan recorded for the entry; when
// File Station's answer is lost it decides whether the entry now at the
// destination is ours (arrived). With an unsettledError it returns where
// below outShare the entry would land, so the caller can record it.
func moveViaFS(s *fsSession, srcShare, outShare string, want entIdent) (string, error) {
	base := filepath.Base(srcShare)
	// Probe for the collision by asking File Station about that one name
	// before the first attempt: the common case goes straight to staging, and
	// no reliance is placed on how the installed DSM encodes collision errors
	// (observed live: generic 1001 with the 1003 detail nested — or absent).
	taken, _, err := s.statShare(outShare + "/" + base)
	if err != nil {
		return "", err
	}
	// A name the destination may store differently goes through staging, so
	// the name it lands under is read back rather than assumed (mayBeRenamed).
	direct := !taken && !mayBeRenamed(base)
	if direct {
		if err := s.track.ahead(outShare + "/" + base); err != nil {
			return "", err
		}
		err := s.copyMoveOnce(srcShare, outShare)
		if err == nil {
			return base, nil
		}
		// A lost reply is not a failed move: the task may have finished with
		// its answer dying on the wire. Before reporting failure, ask where
		// the file actually is — source still there means nothing happened;
		// source gone and the name present at the destination means the move
		// SUCCEEDED and must be reported as such, or the caller tells the
		// user a completed move failed (and never verifies it).
		if moveOutcomeUnknown(err) {
			if s.sourceLeaves(srcShare) {
				return s.arrived(outShare+"/"+base, base, want)
			}
			// Still in place, and nothing says whether File Station is still
			// moving it. Reported unsettled, never as a plain failure: a move
			// that then completes would land a copy nobody recorded, and a
			// later scan could take it for an original.
			return base, unsettledError{dest: outShare}
		}
		if !worthStaging(err) {
			return "", s.leftBehind(err, srcShare, outShare+"/"+base)
		}
		if !isCollision(err) {
			// A generic failure code earns the staging retry only when the name
			// really is taken at the destination. Otherwise the retry would fail
			// the same way — or worse: a directory File Station moved HALF of
			// before failing has its name at the destination and its remainder
			// at the source, and staging the remainder would split it across two
			// names. Source and destination both present for a directory is
			// therefore reported, not staged.
			there, _, perr := s.statShare(outShare + "/" + base)
			if perr != nil || !there {
				return "", err
			}
			if srcThere, _, serr := s.statShare(srcShare); serr == nil && !srcThere {
				return s.arrived(outShare+"/"+base, base, want)
			}
			if want.isDir {
				return "", fmt.Errorf("%v — a folder named %q now exists at the destination while the source is still in place, so File Station may have moved part of it; check both before retrying", err, base)
			}
		}
	}
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	tmp := ".dupfinder-tmp-" + hex.EncodeToString(buf)
	tmpShare := outShare + "/" + tmp
	// Journaled before it exists, so a stop right after it is made leaves no
	// folder nothing knows about (tidy.go).
	if err := s.track.staging(tmpShare); err != nil {
		return "", err
	}
	if err := s.createFolder(outShare, tmp, false); err != nil {
		return "", err
	}
	if err := s.copyMoveOnce(srcShare, tmpShare); err != nil {
		// No answer at all — from the move, or from File Station's task list
		// — and the move may still be running: a copy to another volume keeps
		// the source in place until its very end. Nothing in the staging
		// folder can say "nothing moved" then: it may be empty, or unreadable,
		// only because the file has not arrived yet. So the same wait as the
		// direct attempt above. A source that leaves means the move ran, and
		// the staging folder is settled below as usual; a source still in
		// place is unsettled, and the staging folder is kept for the entry to
		// land in. finalName then names where in it, so the request records
		// that as a copy this app put there.
		if moveOutcomeUnknown(err) && !s.sourceLeaves(srcShare) {
			return tmp + "/" + base, unsettledError{dest: tmpShare}
		}
		// The staging folder may be holding the ONLY copy — whatever the
		// error said. A coded reply does not mean the move did not happen:
		// the task had already been started, and a coded error can come
		// back from the status poll after data moved — a directory moved
		// member by member, or a transient code on a task that in fact
		// finished. Deleting on that evidence would be permanent data loss,
		// so the folder is removed only when the entry is CONFIRMED absent
		// from it — under any name, since the destination may have renamed
		// it; anything less certain parks, visibly and by path.
		//
		// The one exception is a FILE whose source is still in place exactly
		// as the scan recorded it, after a coded answer: then what arrived is
		// a copy, not the file — most often one cut short by the destination
		// filling up — and reporting it "parked" would tell the user the file
		// had left when it had not (cutShortCopy).
		name, there, serr := s.stagedName(tmpShare, base)
		switch {
		case serr == nil && !there:
			s.removeEmptyFolder(tmpShare)
		case serr == nil && !want.isDir && !moveOutcomeUnknown(err) && s.sourceIntact(srcShare, want):
			err = s.cutShortCopy(err, tmpShare, base, name, want)
		case serr != nil && !want.isDir && s.sourceIntact(srcShare, want):
			// The staging folder could not even be looked into, but the file
			// is still where it was, exactly as scanned: it did not leave, so
			// it is not "parked", and its row must stay.
			err = fmt.Errorf("%v — nothing was moved and the original is untouched, but File Station may have left a copy in %s; check it before deleting anything", err, tmpShare)
		default:
			if name == "" {
				name = base
			}
			return "", parkedError{tmpShare: tmpShare, name: name, cause: err}
		}
		if direct {
			// The direct attempt above failed first, and may have left
			// something under the name it was aimed at.
			err = s.leftBehind(err, srcShare, outShare+"/"+base)
		}
		return "", err
	}
	name := base
	if mayBeRenamed(base) {
		var there bool
		if name, there, err = s.stagedName(tmpShare, base); err != nil {
			return "", parkedError{tmpShare: tmpShare, name: base, cause: err}
		} else if !there {
			return "", parkedError{tmpShare: tmpShare, name: base, cause: errors.New("nothing arrived in the staging folder, though File Station reported the move finished")}
		}
	}
	return s.claimFromStaging(tmpShare, name, outShare, want)
}

// sourceIntact reports whether the entry at srcShare is still there exactly
// as the scan recorded it: its type, size and modified time.
func (s *fsSession) sourceIntact(srcShare string, want entIdent) bool {
	info, err := s.getInfo([]string{srcShare}, []string{"size", "time"})
	if err != nil {
		return false
	}
	e, ok := info[srcShare]
	if !ok || !e.exists() {
		return false
	}
	_, same := identMatches(e, []entIdent{want})
	return same
}

// cutShortCopy settles a move into a staging folder that File Station
// refused with a coded answer while the source file is still in place as
// the scan recorded it, so what arrived there is a copy rather than the file.
// A copy smaller than the file is one cut short — the destination filling up
// partway is the usual cause — and holds nothing the original does not: it
// is removed with the staging folder. Anything else is left where it is and
// reported, since nothing more than size and time says it is spare.
func (s *fsSession) cutShortCopy(err error, tmpShare, base, name string, want entIdent) error {
	p := tmpShare + "/" + name
	if info, ierr := s.getInfo([]string{p}, []string{"size", "time"}); ierr == nil && ownStagedName(base, name) {
		if e, ok := info[p]; ok && e.exists() && !e.IsDir && e.Additional.Size < want.size {
			if s.removeFile(p) == nil && s.removeEmptyFolder(tmpShare) == nil {
				return fmt.Errorf("%v — nothing was moved and the original is untouched; the incomplete copy File Station left at the destination was removed", err)
			}
		}
	}
	return fmt.Errorf("%v — nothing was moved and the original is untouched, but File Station left a copy in %s; check it before deleting anything", err, tmpShare)
}

// ownStagedName reports whether the entry called name in a staging folder can
// be the copy of base: the same name, or the name a destination that cannot
// store some characters gives it, each such character replaced by "-" and a
// trailing dot or space dropped (as measured on an exFAT disk). Anything else
// someone else put there, however small, and it is never deleted as a spare.
func ownStagedName(base, name string) bool {
	if name == base {
		return true
	}
	if !mayBeRenamed(base) {
		return false
	}
	b := []rune(strings.TrimRight(base, ". "))
	n := []rune(name)
	if len(b) != len(n) {
		return false
	}
	for i := range b {
		if n[i] == b[i] {
			continue
		}
		if n[i] != '-' || !(b[i] < 0x20 || strings.ContainsRune(`"*:<>?\|`, b[i])) {
			return false
		}
	}
	return true
}

// leftBehind completes the report of a move File Station refused, aimed at a
// name that was free when it began. The name taken now, with the source still
// in place, means File Station most likely left an incomplete copy there —
// the destination filling up partway is the usual cause. Nothing is deleted
// on that evidence, since another writer may have taken the name meanwhile:
// the user is told where to look.
func (s *fsSession) leftBehind(err error, srcShare, destPath string) error {
	if there, _, serr := s.statShare(destPath); serr != nil || !there {
		return err
	}
	if srcThere, _, serr := s.statShare(srcShare); serr == nil && !srcThere {
		return fmt.Errorf("%v — and the original is no longer where it was: File Station may have moved it to %s, perhaps incompletely; check there before deleting anything", err, destPath)
	}
	return fmt.Errorf("%v — the original is still in place, but File Station may have left an incomplete copy at %s; check it before relying on it", err, destPath)
}

// claimFromStaging is a staged move's final hop: the entry named base waits
// in tmpShare (a staging folder inside outShare, so the hop is a rename on
// one filesystem), and is renamed to the first free name in outShare —
// base itself or a " (n)" variant — then moved there, retrying when another
// writer takes the name between the probe and the claim. It returns the name
// the entry landed under. Any failure leaves the entry parked in tmpShare and
// says so (parkedError); the staging folder is removed only once it is empty.
// want decides, when File Station's answer is lost, whether the entry found
// at the destination is this one (arrived).
func (s *fsSession) claimFromStaging(tmpShare, base, outShare string, want entIdent) (string, error) {
	cur := base
	for tries := 0; tries < nameClaimTries; tries++ {
		free, err := s.firstFreeName(outShare, base)
		if err != nil {
			return "", parkedError{tmpShare: tmpShare, name: cur, cause: err}
		}
		if free != cur {
			if err := s.rename(tmpShare+"/"+cur, free); err != nil {
				return "", parkedError{tmpShare: tmpShare, name: cur, cause: err}
			}
			cur = free
		}
		if err := s.track.ahead(outShare + "/" + cur); err != nil {
			return "", parkedError{tmpShare: tmpShare, name: cur, cause: err}
		}
		err = s.copyMoveOnce(tmpShare+"/"+cur, outShare)
		if err == nil {
			// The file is at its destination — the move SUCCEEDED. Failing to
			// remove the now-empty staging folder is untidy, not a failure:
			// returned as an error it would make handleMove leave the row
			// unpruned and tell the user a completed move had failed. Log and
			// move on.
			if derr := s.removeEmptyFolder(tmpShare); derr != nil {
				log.Printf("move staging folder %s could not be removed: %v", tmpShare, derr)
			}
			return cur, nil
		}
		// The final hop's reply can be lost too. The file is then at exactly
		// one of two places; ask the staging folder FIRST — a name present at
		// the destination could be another process's win, but our copy still
		// sitting in staging is unambiguous.
		if moveOutcomeUnknown(err) {
			if inTmp, _, terr := s.statShare(tmpShare + "/" + cur); terr == nil && !inTmp {
				name, aerr := s.arrived(outShare+"/"+cur, cur, want)
				if aerr == nil {
					if derr := s.removeEmptyFolder(tmpShare); derr != nil {
						log.Printf("move staging folder %s could not be removed: %v", tmpShare, derr)
					}
				}
				return name, aerr
			}
		}
		if !worthStaging(err) {
			return "", parkedError{tmpShare: tmpShare, name: cur, cause: err}
		}
		// A staging-worthy error while File Station still reports the name as
		// free is not a collision — report it rather than spinning.
		if n2, lerr := s.firstFreeName(outShare, base); lerr != nil || n2 == cur {
			return "", parkedError{tmpShare: tmpShare, name: cur, cause: err}
		}
	}
	return "", parkedError{tmpShare: tmpShare, name: cur, cause: fmt.Errorf("could not find a free name for %s", base)}
}

// sourceLeaves settles where a move whose answer was lost stands, from the
// source's side: it reports true once File Station says the source is gone.
// A source still in place is not proof that nothing happened — a move to
// another volume copies first and removes the source only at the end, so a
// lost answer to the request that STARTED it leaves the source in place
// while the copy runs. So the source is watched through statusGiveUp before
// the move is called failed; a move that really never started costs that
// wait and nothing else.
func (s *fsSession) sourceLeaves(srcShare string) bool {
	deadline := time.Now().Add(statusGiveUp)
	delay := 200 * time.Millisecond
	for {
		if there, _, err := s.statShare(srcShare); err == nil && !there {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(delay)
		if delay < 2*time.Second {
			delay *= 2
		}
	}
}

// arrived settles a move whose answer was lost, once the source is known to
// be gone: the entry at share must be OURS — the type, size and modified time
// that left — so a namesake another writer put there is not mistaken for the
// file that was moved. A match is a completed move. Anything else is reported
// with the source gone (movedButError), so the row prunes and the message
// says where to look rather than claiming a success nobody verified.
func (s *fsSession) arrived(share, name string, want entIdent) (string, error) {
	if info, err := s.getInfo([]string{share}, []string{"size", "time"}); err == nil {
		if e, ok := info[share]; ok && e.exists() {
			if _, same := identMatches(e, []entIdent{want}); same {
				return name, nil
			}
		}
	}
	return "", movedButError{"File Station's answer to the move was lost and the source is gone, but no entry matching the original's size and modified time is at the destination — check both locations before deleting anything"}
}

// fsCannotAddress reports whether File Station's API refuses to see an entry
// with this name. DSM filters the macOS metadata pair out of every listing,
// and not just from list: getinfo answers code 418 for them, which is
// indistinguishable from "no such file". Since every move this package
// performs goes through File Station, such an entry can be FOUND by the
// scanner's own walk (which reads the directory directly) but never moved;
// left to File Station, the move fails with a bare "no such file or folder"
// for a file the scan has just read. The UI disables the checkbox on these
// rows and the daemon refuses them with an honest reason.
//
// Measured on DSM 7.4. The two clauses were established DIFFERENTLY, and the
// distinction is worth keeping because it says how much each one is worth:
//
//   - ".DS_Store", exactly and CASE-SENSITIVELY. Directly measured: a
//     .DS_Store uploaded fine, the scanner's own walk read it (15 bytes), and
//     File Station's list omitted it while getinfo answered code 418 — the
//     same answer it gives for a file that is not there. ".ds_store" and
//     ".Ds_StOrE" are fully visible and movable, so the comparison must stay
//     case-sensitive. Note isTempName LOWERCASES, so those variants are junk
//     to the Temporary Files tool while remaining perfectly movable; matching
//     case-insensitively here would disable the checkbox on rows that work.
//   - any name beginning "._" (AppleDouble). Established INDIRECTLY: File
//     Station refuses to produce such a name at all — upload answers 418, and
//     renaming an existing file to "._sidecar" answers 418 too — so no probe
//     file could be created through the API and list/getinfo/move were never
//     exercised against a real one. What is proven is that File Station
//     rejects the name wherever it is asked to act on it, which is the same
//     conclusion for our purposes. These files are not hypothetical: macOS
//     writes them over SMB/AFP, so a real NAS has them even though the API
//     cannot make one.
//
// Both clauses cover DIRECTORIES as well as files. The test is on the entry's
// OWN name, so a folder is not unmovable merely because it CONTAINS one of
// these — which is what lets a junk-only folder move with its junk inside.
//
// Re-derive with the same probes if a DSM upgrade seems to change this, and
// check upload's success flag before believing an absence.
func fsCannotAddress(name string) bool {
	return name == ".DS_Store" || strings.HasPrefix(name, "._")
}

// fsCannotAddressPath is fsCannotAddress over the whole path: the entry's own
// name as above, and any path that is not valid UTF-8 — a Latin-1 or
// Shift-JIS name copied in over rsync, NFS or a USB drive (SMB and AFP
// convert names to UTF-8 on the way in, so File Station never meets one
// from there). This clause is INFERRED, not measured: File Station's
// parameters are JSON, its own encoder rewrites such bytes as U+FFFD on the
// way out (measured through the daemon's reader, which is why bytesafe.go
// exists), and DSM's shell fixes for these names are rename tools, not File
// Station. Whether its parser would accept the raw bytes back is unknown
// until probed on a NAS; refusing here is right either way, since a failed
// attempt would answer "no such file or folder" for a file the scan has
// just read. Unlike the name clauses this one covers the whole path: a
// valid name inside such a folder is just as unreachable.
func fsCannotAddressPath(p string) bool {
	return fsCannotAddress(filepath.Base(p)) || !utf8.ValidString(p)
}

// --------------------------------------------------------- share listing

// folderIsEmpty reports whether a share-space folder holds no entry at all,
// per File Station's listing. Used to tidy a batch folder that received
// nothing; unlike folderHoldsOnlyJunk it accepts no entry of any kind.
func (s *fsSession) folderIsEmpty(folderShare string) (bool, error) {
	var data struct {
		Total int `json:"total"`
	}
	fp := []byte(jsonQuote(folderShare))
	if err := s.call("SYNO.FileStation.List", "list", url.Values{
		"folder_path": {string(fp)},
		"offset":      {"0"},
		"limit":       {"1"},
	}, &data); err != nil {
		return false, err
	}
	return data.Total == 0, nil
}

// folderHoldsOnlyJunk reports whether a share-space folder holds nothing but
// disposable junk, per File Station's own listing. This is the empty-folders
// tool's definition of "empty": zero entries, or entries that are all either
// files the Temporary Files tool itself would list (isTempName — one shared
// list decides what "useless" means everywhere), Synology's @eaDir
// thumbnail cache, which DSM regenerates on demand, or ordinary folders
// whose own listings pass the same test, at every depth. Folders are judged
// by innerDir, as in the native half: a hidden one, a junk-named one or a
// system one rejects — a folder whose only child is .git is a repository,
// not clutter — and so does any error, a Stop, or a reading past
// emptyCheckMax: unknown contents must never read as empty.
//
// Two measured DSM behaviours this leans on: dotFILES like .keep and
// .htaccess DO come back from list, so real content cannot hide from this
// answer — the sole exceptions are .DS_Store and ._* AppleDouble files,
// which DSM filters from list AND getinfo (measured on DSM 7.4: getinfo
// answers code 418 for them). Those never appear here at all, and it
// does not matter: the native walk classifies exactly those names as junk
// upstream, so the two layers agree without seeing the same entries.
//
// One listing call per folder inside, plus one per further page: the same
// folders the walk has just read, so confirming costs no more round trips
// than the empty folders found. Each page asks for the entries after the
// ones received, not after the ones asked for, so a DSM that answers a
// listing in smaller pieces cannot make this skip any. A page whose reply is
// too large to read — very long names — is asked for again at half the size,
// down to one entry at a time.
func (s *fsSession) folderHoldsOnlyJunk(folderShare string, cancel chan struct{}) (bool, error) {
	page := 500
	seen := 0
	todo := []string{folderShare}
	for len(todo) > 0 {
		dir := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		for off := 0; ; {
			if cancelled(cancel) {
				return false, errors.New("the scan was stopped")
			}
			var data struct {
				Files []struct {
					Name  string `json:"name"`
					IsDir bool   `json:"isdir"`
				} `json:"files"`
				Total int `json:"total"`
			}
			if err := s.call("SYNO.FileStation.List", "list", url.Values{
				"folder_path": {jsonQuote(dir)},
				"offset":      {strconv.Itoa(off)},
				"limit":       {strconv.Itoa(page)},
			}, &data); err != nil {
				if errors.Is(err, errReplyTooLarge) && page > 1 {
					page /= 2
					continue
				}
				return false, err
			}
			for _, f := range data.Files {
				if seen++; seen > emptyCheckMax {
					return false, tooManyToCheck()
				}
				if f.IsDir {
					skip, reject := innerDir(f.Name)
					if reject {
						return false, nil
					}
					if !skip {
						todo = append(todo, dir+"/"+f.Name)
					}
					continue
				}
				if !isTempName(f.Name) {
					return false, nil
				}
			}
			off += len(data.Files)
			if len(data.Files) == 0 || off >= data.Total {
				break
			}
		}
	}
	return true, nil
}

// mayBeRenamed reports whether a destination's file system may be unable to
// store name as it is. File Station then gives the copy another name and
// says nothing: measured on DSM 7.4.1 copying onto an exFAT USB disk,
// "what?.bin" arrives as "what-.bin" and "a:b.bin" as "a-b.bin", with the
// task reported finished and no error. These are the characters FAT, exFAT
// and NTFS refuse, plus the trailing dot or space Windows file systems drop.
// A name like this always travels through a fresh staging folder, where the
// one entry the folder holds is the copy, whatever it ended up called.
func mayBeRenamed(name string) bool {
	for _, r := range name {
		if r < 0x20 || strings.ContainsRune(`"*:<>?\|`, r) {
			return true
		}
	}
	return strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ")
}

// stagedName is the name the entry File Station put into the fresh staging
// folder tmpShare has there: base when the name was kept, otherwise the
// folder's only entry. The folder is new, hidden and this request's alone,
// so whatever it holds is the entry. ok is false when it holds nothing. An
// error — the folder cannot be listed, or holds more than one entry — means
// the caller cannot tell, and must treat the folder as possibly holding the
// only copy.
func (s *fsSession) stagedName(tmpShare, base string) (name string, ok bool, err error) {
	there, _, err := s.statShare(tmpShare + "/" + base)
	if err != nil {
		return "", false, err
	}
	if there {
		return base, true, nil
	}
	var data struct {
		Files []struct {
			Name string `json:"name"`
		} `json:"files"`
	}
	if err := s.call("SYNO.FileStation.List", "list", url.Values{
		"folder_path": {jsonQuote(tmpShare)},
		"offset":      {"0"},
		"limit":       {"10"},
	}, &data); err != nil {
		return "", false, err
	}
	var names []string
	for _, f := range data.Files {
		if f.Name != "@eaDir" { // DSM's thumbnail cache, made on its own
			names = append(names, f.Name)
		}
	}
	switch len(names) {
	case 0:
		return "", false, nil
	case 1:
		return names[0], true, nil
	}
	return "", false, fmt.Errorf("the staging folder %s holds %d entries", tmpShare, len(names))
}

// firstFreeName returns base if the destination folder does not hold it,
// else the first free " (n)" variant. It asks File Station about the
// specific names it needs rather than listing the folder: a destination
// holding a million entries costs the same one or two calls as an empty one,
// and nothing about the answer depends on how large the folder is. The bound
// exists only so a pathological destination cannot spin forever: it takes a
// destination already holding base plus 10 000 " (n)" variants of it to reach.
func (s *fsSession) firstFreeName(folderShare, base string) (string, error) {
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" {
		// A leading-dot name is ALL extension to filepath.Ext, which leaves
		// no stem and turns ".DS_Store" into " (1).DS_Store" — the original
		// name destroyed, the copy no longer hidden. temp_files hardcodes
		// ".ds_store" and ".apdisk", so a flat move of a Mac-written share
		// hits this on its second file. Append instead.
		stem, ext = base, ""
	}
	for i := 0; i < 10000; i++ {
		cand := base
		if i > 0 {
			cand = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		}
		taken, _, err := s.statShare(folderShare + "/" + cand)
		if err != nil {
			return "", err
		}
		if !taken {
			return cand, nil
		}
	}
	return "", fmt.Errorf("could not find a free name for %s", base)
}

// allocBatchFolder creates a NEW folder named base — or the first free " (n)"
// variant — inside destShare, and returns the name it allocated. Unlike the
// origin chain mirrored beneath it, this folder must never be reused: a batch
// merging into an earlier batch's tree would put two different moves' files in
// one place, and it is precisely this folder's freshness that lets every moved
// file keep its original name. So it is created with force_parent=false, the
// allocating form that FAILS on a name already taken, never the idempotent
// mkdir -p form.
//
// firstFreeName treats any taken name as taken, file or folder alike, so an
// existing FILE called "Duplicates" is enumerated past rather than fought
// with. Its probe and the create that follows are not atomic, and DSM
// collapses CreateFolder failures into a generic code, so a failed create
// cannot be read as "collision" from its error. The name is re-probed
// instead: taken now means another writer won the race and the next candidate
// is tried; still free means the failure was genuine (permissions, quota, a
// read-only share) and it is reported rather than spun on — the same
// reasoning, and the same 25-try bound, as moveViaFS's final hop.
//
// A CreateFolder whose reply is lost leaves one stray empty folder and the
// batch takes the next name. File Station has no create-and-return-path call,
// so that residual is unavoidable; it is visible and harmless.
func (s *fsSession) allocBatchFolder(destShare, base string) (string, error) {
	for tries := 0; tries < nameClaimTries; tries++ {
		name, err := s.firstFreeName(destShare, base)
		if err != nil {
			return "", err
		}
		cerr := s.createFolder(destShare, name, false)
		if cerr == nil {
			return name, nil
		}
		if taken, _, serr := s.statShare(destShare + "/" + name); serr != nil || !taken {
			return "", cerr
		}
	}
	return "", fmt.Errorf("could not create a folder named %s in the destination", base)
}

// statShare reports whether a share path exists and is a directory,
// per File Station (getinfo returns per-file code 408 — or errors with it —
// for missing paths).
func (s *fsSession) statShare(pathShare string) (exists, isdir bool, err error) {
	info, err := s.getInfo([]string{pathShare}, nil)
	if err != nil {
		var fe *fsError
		if errors.As(err, &fe) && fe.hasCode(408) {
			return false, false, nil
		}
		return false, false, err
	}
	e, ok := info[pathShare]
	if !ok || !e.exists() {
		return false, false, nil
	}
	return true, e.IsDir, nil
}

// listShares builds the volume overview from File Station's shared-folder
// listing: shares grouped by the volume their real_path lives on, with the
// volume totals from volume_status.
func (s *fsSession) listShares() ([]volInfo, error) {
	var data struct {
		Shares []struct {
			Name       string `json:"name"`
			Additional struct {
				RealPath     string `json:"real_path"`
				VolumeStatus struct {
					Free  int64 `json:"freespace"`
					Total int64 `json:"totalspace"`
				} `json:"volume_status"`
			} `json:"additional"`
		} `json:"shares"`
	}
	if err := s.call("SYNO.FileStation.List", "list_share", url.Values{
		"additional": {jsonArr("real_path", "volume_status")},
		"limit":      {"0"},
	}, &data); err != nil {
		return nil, err
	}
	byVol := map[string]*volInfo{}
	var order []string
	for _, sh := range data.Shares {
		root := ""
		for _, v := range listVolumes() {
			if strings.HasPrefix(sh.Additional.RealPath, v+"/") {
				root = v
				break
			}
		}
		if root == "" {
			continue
		}
		vi, ok := byVol[root]
		if !ok {
			name := strings.TrimPrefix(filepath.Base(root), "volume")
			if name != filepath.Base(root) {
				name = "Volume " + name
			} else {
				name = filepath.Base(root)
			}
			vi = &volInfo{
				Name: name, Path: root,
				Total: sh.Additional.VolumeStatus.Total,
				Used:  sh.Additional.VolumeStatus.Total - sh.Additional.VolumeStatus.Free,
			}
			byVol[root] = vi
			order = append(order, root)
		}
		// The name/path PAIR ships to the UI: share space and volume space
		// are only connectable through it (external share names differ from
		// their directory), so the client must never rebuild one side from
		// the other by concatenation.
		vi.Shares = append(vi.Shares, shareRef{
			Name: sh.Name, Path: filepath.Clean(sh.Additional.RealPath),
		})
	}
	sort.Strings(order)
	out := make([]volInfo, 0, len(order))
	for _, root := range order {
		vi := byVol[root]
		sort.Slice(vi.Shares, func(i, j int) bool {
			return strings.ToLower(vi.Shares[i].Name) < strings.ToLower(vi.Shares[j].Name)
		})
		out = append(out, *vi)
	}
	return out, nil
}

// -------------------------------------------------- file info / existence

// fsEntry is one File Station getinfo result. A non-zero Code marks a path
// File Station could not answer for (408 = no such file), which for our
// purposes means "not usable/nonexistent".
type fsEntry struct {
	Path       string `json:"path"`
	Name       string `json:"name"`
	IsDir      bool   `json:"isdir"`
	Code       int    `json:"code"`
	Additional struct {
		Size int64 `json:"size"`
		Time struct {
			Crtime int64 `json:"crtime"`
			Mtime  int64 `json:"mtime"`
		} `json:"time"`
	} `json:"additional"`
}

func (e fsEntry) exists() bool { return e.Code == 0 }

// getInfo asks File Station about the given share-space paths (batched).
// additional is the guide's additional-fields list (nil for existence-only
// probes). Paths missing from the result map do not exist.
func (s *fsSession) getInfo(shares []string, additional []string) (map[string]fsEntry, error) {
	out := map[string]fsEntry{}
	const batch = 100
	for i := 0; i < len(shares); i += batch {
		j := i + batch
		if j > len(shares) {
			j = len(shares)
		}
		arr := []byte(jsonArr(shares[i:j]...))
		v := url.Values{"path": {string(arr)}}
		if len(additional) > 0 {
			v.Set("additional", jsonArr(additional...))
		}
		var data struct {
			Files []fsEntry `json:"files"`
		}
		if err := s.call("SYNO.FileStation.List", "getinfo", v, &data); err != nil {
			return nil, err
		}
		asked := map[string]bool{}
		for _, p := range shares[i:j] {
			asked[p] = true
		}
		for k, f := range data.Files {
			if !asked[f.Path] && len(data.Files) == j-i {
				// DSM answered under a path that is not one this call asked
				// about — a name outside UTF-8 rewritten by its own encoder is
				// the known cause — and it answered every path in the order
				// asked. Position, not the echoed spelling, then says which
				// question this answer belongs to.
				f.Path = shares[i+k]
			}
			out[f.Path] = f
		}
	}
	return out, nil
}

// ------------------------------------------------------- creation times

// crtimeWorkers is the fan-out for creation-time batches. The batches are
// independent getinfo calls, and on large scans sequential round trips would
// dominate created-date time; 4 matches the scanner's own hashing worker cap
// — enough to hide per-call latency without leaning on DSM's web server.
const crtimeWorkers = 4

// fetchCrtimes returns File Station's creation times for the given volume
// paths — the same value File Station's Created Date column shows,
// including on kernels where statx is unavailable and Synology-private
// otherwise. Failures are silently partial: anything missing from the
// result simply has no Created Date (there is no native fallback). cancel
// (a scan's cancel channel; nil allowed) stops the fetch early with partial
// results; prog, when set, receives monotonic (done, total) path counts.
func (s *fsSession) fetchCrtimes(volPaths []string, cancel chan struct{}, prog func(done, total int)) map[string]time.Time {
	byShare := map[string]string{}
	var shares []string
	for _, p := range volPaths {
		if sp, err := s.shareSpacePath(p); err == nil {
			byShare[sp] = p
			shares = append(shares, sp)
		}
	}
	return s.fetchCrtimesShares(shares, byShare, cancel, prog)
}

func (s *fsSession) fetchCrtimesShares(shares []string, byShare map[string]string, cancel chan struct{}, prog func(done, total int)) map[string]time.Time {
	out := map[string]time.Time{}
	const batch = 100
	if len(shares) == 0 {
		return out
	}
	nBatches := (len(shares) + batch - 1) / batch
	workers := crtimeWorkers
	if nBatches < workers {
		workers = nBatches
	}
	// done is advanced and prog invoked under mu, so progress reports never
	// run backwards even though batches finish out of order.
	var (
		mu   sync.Mutex
		done int
		wg   sync.WaitGroup
	)
	ch := make(chan []string)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range ch {
				if cancelled(cancel) {
					continue
				}
				info, err := s.getInfo(b, []string{"time"})
				mu.Lock()
				done += len(b)
				if err == nil {
					for p, f := range info {
						if vol, ok := byShare[p]; ok && f.exists() && f.Additional.Time.Crtime > 0 {
							out[vol] = time.Unix(f.Additional.Time.Crtime, 0)
						}
					}
				} // errors stay silently partial, as documented
				if prog != nil {
					prog(done, len(shares))
				}
				mu.Unlock()
			}
		}()
	}
	// Batches are cut as they are fed, not materialized up front: on a scan
	// window of millions of paths a slice of slices would be pure overhead.
	for i := 0; i < len(shares); i += batch {
		if cancelled(cancel) {
			break
		}
		j := i + batch
		if j > len(shares) {
			j = len(shares)
		}
		ch <- shares[i:j]
	}
	close(ch)
	wg.Wait()
	return out
}

// applyCrtimes patches the Created column of a finished result set with
// File Station's values, so the app displays exactly what File Station
// does. Anything the API cannot answer stays blank — Created Dates are
// File Station's alone, never a native approximation. cancel/prog pass
// through to the parallel fetch: a cancelled scan stores its results with
// whatever creation times had already arrived.
func applyCrtimes(sess *fsSession, res *toolResult, cancel chan struct{}, prog func(done, total int)) {
	// Only rows still without a value: under Created matching every duplicate
	// row already carries the answer from the per-window fetch, and asking
	// again would cost a thousand repeated round trips at the result cap.
	var paths []string
	for i := range res.Files {
		if res.Files[i].Created == "" {
			paths = append(paths, filepath.Join(res.Files[i].Dir, res.Files[i].Name))
		}
	}
	for gi := range res.Groups {
		for fi := range res.Groups[gi].Files {
			f := &res.Groups[gi].Files[fi]
			if f.Created == "" {
				paths = append(paths, filepath.Join(f.Dir, f.Name))
			}
		}
	}
	if len(paths) == 0 {
		return
	}
	ct := sess.fetchCrtimes(paths, cancel, prog)
	if len(ct) == 0 {
		return
	}
	for i := range res.Files {
		if t, ok := ct[filepath.Join(res.Files[i].Dir, res.Files[i].Name)]; ok {
			res.Files[i].Created = fmtTime(t)
		}
	}
	for gi := range res.Groups {
		for fi := range res.Groups[gi].Files {
			f := &res.Groups[gi].Files[fi]
			if t, ok := ct[filepath.Join(f.Dir, f.Name)]; ok {
				f.Created = fmtTime(t)
			}
		}
	}
}

// exportViaFS uploads the report, stepping to the next free " (n)" name
// (per File Station's listing) on a collision, and returns the name
// actually written.
func exportViaFS(s *fsSession, destShare, name string, content []byte) (string, error) {
	cur := name
	for tries := 0; tries < 100; tries++ {
		err := s.upload(destShare, cur, content)
		if err == nil {
			return cur, nil
		}
		if !isUploadCollision(err) {
			return "", err
		}
		next, lerr := s.firstFreeName(destShare, name)
		if lerr != nil {
			return "", err
		}
		if next == cur {
			return "", err // the listing says free but the upload collides
		}
		cur = next
	}
	return "", fmt.Errorf("could not find a free name for %s", name)
}
