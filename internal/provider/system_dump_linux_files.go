// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

const (
	dumpRedacted = "<redacted>"
	// dumpSensitiveWords are name fragments whose values are treated as secrets.
	dumpSensitiveWords = `password|passwd|secret|token|credential|private.?key|api.?key|access.?key`
)

var (
	dumpURLCredentials = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/\s:@"']+:[^/\s@"']*@`)
	dumpAuthHeader     = regexp.MustCompile(`(?i)(authorization["']?\s*[:=]\s*["']?\s*(?:bearer|basic)\s+)[^\s"',]+`)
	dumpBearer         = regexp.MustCompile(`(?i)(\bbearer\s+)[A-Za-z0-9\-._~+/]{8,}=*`)
	dumpFlagSecret     = regexp.MustCompile(`(?i)(--(?:token|discovery-token-ca-cert-hash|certificate-key|password)(?:=|\s+))[^\s"']+`)
	dumpBootstrapToken = regexp.MustCompile(`\b[a-z0-9]{6}\.[a-z0-9]{16}\b`)
	dumpPassword       = regexp.MustCompile(`(?i)((?:password|passwd)["']?\s*[=:]\s*["']?)[^\s"',}]+`)
	dumpKeyValue       = regexp.MustCompile(`(?i)((?:client-key-data|client-certificate-data|token|access_token|refresh_token|secret_key|api_key|apikey)["']?\s*[=:]\s*["']?)[^\s"',}]+`)
	dumpPrivateKey     = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	dumpSecretLine     = regexp.MustCompile(`(?im)^(\s*["']?[A-Za-z0-9_.-]*(?:secret|token|password|passwd|credential)[A-Za-z0-9_.-]*["']?\s*[:=]\s*).+$`)
	dumpSensitiveKey   = regexp.MustCompile(`(?i)(` + dumpSensitiveWords + `)`)
	// dumpEnvNameValue matches {"name": "DB_PASSWORD", "value": "..."} pairs in JSON text, also
	// when the JSON is embedded with escaped quotes in another JSON string.
	dumpEnvNameValue = regexp.MustCompile(`(?i)(\\*"name\\*"\s*:\s*\\*"[^"\\]*(?:` + dumpSensitiveWords + `)[^"\\]*\\*"\s*,\s*\\*"value\\*"\s*:\s*\\*")(.*?)(\\*"\s*[,}\]])`)
	// dumpEnvValueName matches the same pair with "value" before "name".
	dumpEnvValueName = regexp.MustCompile(`(?i)(\\*"value\\*"\s*:\s*\\*")((?:[^"\\\r\n]|\\.)*?)(\\*"\s*,\s*\\*"name\\*"\s*:\s*\\*"[^"\\]*(?:` + dumpSensitiveWords + `)[^"\\]*\\*")`)
	// dumpQuotedSensitiveKey matches string members with a sensitive key, e.g. "clientSecret": "...",
	// in JSON that could not be parsed or that is embedded in other text.
	dumpQuotedSensitiveKey = regexp.MustCompile(`(?im)(\\*"([A-Za-z0-9_.-]*(?:` + dumpSensitiveWords + `)[A-Za-z0-9_.-]*)\\*"\s*:\s*\\*")((?:[^"\\\r\n]|\\.)*?)(\\*"[ \t]*(?:[,}\]]|$))`)
	// dumpEnvLine matches "NAME: value" and "NAME=value" lines with a sensitive name, e.g. the
	// environment of containers in kubectl describe output.
	dumpEnvLine    = regexp.MustCompile(`(?im)^([ \t]*[A-Za-z0-9_.-]*(?:` + dumpSensitiveWords + `)[A-Za-z0-9_.-]*[ \t]*[:=][ \t]*)(\S[^\r\n]*)$`)
	dumpUnsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]`)
)

// redactDumpText masks credentials in free text such as logs and command output.
func redactDumpText(text string) string {
	text = dumpPrivateKey.ReplaceAllString(text, dumpRedacted)
	text = dumpURLCredentials.ReplaceAllString(text, "${1}"+dumpRedacted+"@")
	text = dumpAuthHeader.ReplaceAllString(text, "${1}"+dumpRedacted)
	text = dumpBearer.ReplaceAllString(text, "${1}"+dumpRedacted)
	text = dumpFlagSecret.ReplaceAllString(text, "${1}"+dumpRedacted)
	text = dumpBootstrapToken.ReplaceAllString(text, dumpRedacted)
	text = dumpPassword.ReplaceAllString(text, "${1}"+dumpRedacted)
	text = dumpKeyValue.ReplaceAllString(text, "${1}"+dumpRedacted)
	text = dumpEnvNameValue.ReplaceAllString(text, "${1}"+dumpRedacted+"${3}")
	text = dumpEnvValueName.ReplaceAllString(text, "${1}"+dumpRedacted+"${3}")
	text = redactDumpQuotedKeys(text)
	return redactDumpEnvLines(text)
}

// redactDumpQuotedKeys masks string values of sensitive quoted keys. Keys ending in "name" or
// "ref" are kept, like in dumpSensitiveJSONKey.
func redactDumpQuotedKeys(text string) string {
	return dumpQuotedSensitiveKey.ReplaceAllStringFunc(text, func(member string) string {
		m := dumpQuotedSensitiveKey.FindStringSubmatch(member)
		if m == nil || !dumpSensitiveJSONKey(m[2]) || m[3] == dumpRedacted || m[3] == "" {
			return member
		}
		return m[1] + dumpRedacted + m[4]
	})
}

// redactDumpEnvLines masks the values of sensitive "NAME: value" lines. Names ending in "name"
// or "ref" (e.g. SecretName) refer to a secret instead of containing one and are kept.
func redactDumpEnvLines(text string) string {
	return dumpEnvLine.ReplaceAllStringFunc(text, func(line string) string {
		m := dumpEnvLine.FindStringSubmatch(line)
		if m == nil {
			return line
		}
		key := strings.ToLower(strings.TrimRight(strings.TrimSpace(m[1]), ":= \t"))
		if strings.HasSuffix(key, "name") || strings.HasSuffix(key, "ref") || strings.TrimSpace(m[2]) == dumpRedacted {
			return line
		}
		return m[1] + dumpRedacted
	})
}

// redactDumpString redacts a JSON string value. Strings that hold a JSON document, such as the
// kubectl.kubernetes.io/last-applied-configuration annotation, are redacted by key as well.
func redactDumpString(value string) string {
	if t := strings.TrimSpace(value); len(t) > 1 && (t[0] == '{' || t[0] == '[') {
		dec := json.NewDecoder(strings.NewReader(t))
		dec.UseNumber()
		var doc any
		if dec.Decode(&doc) == nil && !dec.More() {
			var out bytes.Buffer
			enc := json.NewEncoder(&out)
			enc.SetEscapeHTML(false)
			if enc.Encode(redactDumpJSONValue(doc)) == nil {
				return strings.TrimSuffix(out.String(), "\n")
			}
		}
	}
	return redactDumpText(value)
}

// redactDumpSensitiveValue replaces the value of a sensitive key. Booleans and null cannot
// carry a secret and are kept for diagnosis.
func redactDumpSensitiveValue(value any) any {
	switch value.(type) {
	case nil, bool:
		return value
	}
	return dumpRedacted
}

// redactDumpConfig masks secrets in a configuration file. JSON documents are redacted by
// key; other formats fall back to text redaction plus masking of secret-like assignments.
func redactDumpConfig(name string, data []byte) []byte {
	if strings.EqualFold(filepath.Ext(name), ".json") {
		var doc any
		if err := json.Unmarshal(data, &doc); err == nil {
			var out bytes.Buffer
			enc := json.NewEncoder(&out)
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			if err := enc.Encode(redactDumpJSONValue(doc)); err == nil {
				return out.Bytes()
			}
		}
	}
	text := redactDumpText(string(data))
	return []byte(dumpSecretLine.ReplaceAllString(text, "${1}"+dumpRedacted))
}

// dumpSensitiveJSONKey reports whether the value of a JSON key (or an environment variable
// name) may hold a secret. Keys that only name or reference a secret, such as secretName or
// secretKeyRef, are kept for diagnosis, like in redactDumpEnvLines.
func dumpSensitiveJSONKey(key string) bool {
	if !dumpSensitiveKey.MatchString(key) {
		return false
	}
	k := strings.ToLower(strings.TrimSpace(key))
	return !strings.HasSuffix(k, "name") && !strings.HasSuffix(k, "ref")
}

func redactDumpJSONValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		sensitiveName := false
		for key, child := range v {
			if strings.EqualFold(key, "name") {
				if name, ok := child.(string); ok && dumpSensitiveJSONKey(name) {
					sensitiveName = true
				}
			}
		}
		for key, child := range v {
			if dumpSensitiveJSONKey(key) || (sensitiveName && strings.EqualFold(key, "value")) {
				v[key] = redactDumpSensitiveValue(child)
				continue
			}
			v[key] = redactDumpJSONValue(child)
		}
		return v
	case []any:
		for i := range v {
			v[i] = redactDumpJSONValue(v[i])
		}
		return v
	case string:
		return redactDumpString(v)
	default:
		return v
	}
}

type dumpJSONFrame struct {
	object        bool
	count         int
	expectKey     bool
	key           string
	sensitiveName bool
}

type dumpJSONScanFrame struct {
	object    bool
	expectKey bool
	key       string
	ordinal   int
	nameSeen  bool
}

// scanDumpJSONSensitiveObjects returns, sorted, the ordinals of the JSON objects (numbered by
// their opening brace in document order) whose "name" member is a string naming a secret, e.g.
// {"value": "...", "name": "DB_PASSWORD"}. It lets redactDumpJSONStream redact the "value"
// member regardless of the member order while still streaming; memory depends only on the
// nesting depth and the number of such objects. If the input ends inside objects (a truncated
// file), the open objects whose name was not read yet are included as well, so a value before
// the cut is not kept merely because its name was cut off. Tokens up to a syntax error are
// evaluated; the redaction pass reports the error itself.
func scanDumpJSONSensitiveObjects(r io.Reader) []int {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	var stack []dumpJSONScanFrame
	var sensitive []int
	objects := 0
	afterValue := func() {
		if n := len(stack); n > 0 && stack[n-1].object {
			stack[n-1].expectKey = true
		}
	}
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		n := len(stack)
		if n > 0 && stack[n-1].object && stack[n-1].expectKey {
			if delim, ok := tok.(json.Delim); ok && delim == '}' {
				stack = stack[:n-1]
				afterValue()
				continue
			}
			stack[n-1].key, _ = tok.(string)
			stack[n-1].expectKey = false
			continue
		}
		if n > 0 && stack[n-1].object && strings.EqualFold(stack[n-1].key, "name") {
			stack[n-1].nameSeen = true
			if s, ok := tok.(string); ok && dumpSensitiveJSONKey(s) {
				sensitive = append(sensitive, stack[n-1].ordinal)
			}
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{':
				stack = append(stack, dumpJSONScanFrame{object: true, expectKey: true, ordinal: objects})
				objects++
				continue
			case '[':
				stack = append(stack, dumpJSONScanFrame{})
				continue
			default:
				stack = stack[:n-1]
			}
		}
		afterValue()
	}
	for _, frame := range stack {
		if frame.object && !frame.nameSeen {
			sensitive = append(sensitive, frame.ordinal)
		}
	}
	// A nested object can complete before its parent's name is seen.
	sort.Ints(sensitive)
	return slices.Compact(sensitive)
}

// redactDumpJSONStream re-encodes JSON from r to w token by token, so memory use does not
// depend on the document size. Values of sensitive keys, and the "value" of a name/value pair
// whose name is sensitive, are replaced; all other strings are redacted as text.
// sensitiveObjects comes from scanDumpJSONSensitiveObjects over the same input, so the "value"
// of such a pair is redacted even when it precedes the "name".
// A truncated document (io.ErrUnexpectedEOF) is returned as written so far.
func redactDumpJSONStream(r io.Reader, w *bufio.Writer, sensitiveObjects []int) error {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	var stack []dumpJSONFrame
	objects, nextSensitive := 0, 0
	// openObject numbers an object like scanDumpJSONSensitiveObjects and reports whether its
	// "name" member is sensitive.
	openObject := func(count int) bool {
		ordinal := objects
		objects += count
		for nextSensitive < len(sensitiveObjects) && sensitiveObjects[nextSensitive] < ordinal {
			nextSensitive++
		}
		return nextSensitive < len(sensitiveObjects) && sensitiveObjects[nextSensitive] == ordinal
	}
	var scratch bytes.Buffer
	enc := json.NewEncoder(&scratch)
	enc.SetEscapeHTML(false)
	writeString := func(s string) error {
		scratch.Reset()
		if err := enc.Encode(s); err != nil {
			return err
		}
		_, err := w.Write(bytes.TrimSuffix(scratch.Bytes(), []byte("\n")))
		return err
	}
	indent := func(depth int) {
		_ = w.WriteByte('\n')
		for i := 0; i < depth; i++ {
			_, _ = w.WriteString("  ")
		}
	}
	// beforeValue writes the separator for the next array element or top-level value.
	beforeValue := func(topLevelCount *int) {
		if len(stack) == 0 {
			if *topLevelCount > 0 {
				_ = w.WriteByte('\n')
			}
			*topLevelCount++
			return
		}
		top := &stack[len(stack)-1]
		if !top.object {
			if top.count > 0 {
				_ = w.WriteByte(',')
			}
			indent(len(stack))
			top.count++
		}
	}
	afterValue := func() {
		if len(stack) > 0 && stack[len(stack)-1].object {
			stack[len(stack)-1].expectKey = true
		}
	}
	sensitiveValue := func() bool {
		if len(stack) == 0 || !stack[len(stack)-1].object {
			return false
		}
		top := stack[len(stack)-1]
		return dumpSensitiveJSONKey(top.key) || (top.sensitiveName && strings.EqualFold(top.key, "value"))
	}

	topLevel := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}

		if len(stack) > 0 && stack[len(stack)-1].object && stack[len(stack)-1].expectKey {
			if delim, ok := tok.(json.Delim); ok && delim == '}' {
				closeDumpJSONContainer(&stack, w, indent)
				afterValue()
				continue
			}
			key, _ := tok.(string)
			top := &stack[len(stack)-1]
			if top.count > 0 {
				_ = w.WriteByte(',')
			}
			indent(len(stack))
			top.count++
			top.key = key
			top.expectKey = false
			if err := writeString(key); err != nil {
				return err
			}
			_, _ = w.WriteString(": ")
			continue
		}

		if delim, ok := tok.(json.Delim); ok && delim == ']' {
			closeDumpJSONContainer(&stack, w, indent)
			afterValue()
			continue
		}

		beforeValue(&topLevel)
		if sensitiveValue() {
			switch t := tok.(type) {
			case bool:
				_, _ = w.WriteString(strconv.FormatBool(t))
			case nil:
				_, _ = w.WriteString("null")
			default:
				if err := writeString(dumpRedacted); err != nil {
					return err
				}
				skipped, err := skipDumpJSONSubtree(dec, tok)
				// Keep the object numbering in step with scanDumpJSONSensitiveObjects.
				openObject(skipped)
				if err != nil {
					return err
				}
			}
			afterValue()
			continue
		}

		switch t := tok.(type) {
		case json.Delim:
			if t == '{' {
				_ = w.WriteByte('{')
				stack = append(stack, dumpJSONFrame{object: true, expectKey: true, sensitiveName: openObject(1)})
			} else {
				_ = w.WriteByte('[')
				stack = append(stack, dumpJSONFrame{})
			}
			continue
		case string:
			if len(stack) > 0 && stack[len(stack)-1].object && strings.EqualFold(stack[len(stack)-1].key, "name") && dumpSensitiveJSONKey(t) {
				stack[len(stack)-1].sensitiveName = true
			}
			if err := writeString(redactDumpString(t)); err != nil {
				return err
			}
		case json.Number:
			_, _ = w.WriteString(t.String())
		case bool:
			_, _ = w.WriteString(strconv.FormatBool(t))
		case nil:
			_, _ = w.WriteString("null")
		}
		afterValue()
	}
}

func closeDumpJSONContainer(stack *[]dumpJSONFrame, w *bufio.Writer, indent func(int)) {
	s := *stack
	top := s[len(s)-1]
	*stack = s[:len(s)-1]
	if top.count > 0 {
		indent(len(*stack))
	}
	if top.object {
		_ = w.WriteByte('}')
	} else {
		_ = w.WriteByte(']')
	}
}

// skipDumpJSONSubtree consumes the remaining tokens of an object or array whose opening
// delimiter was tok, so the content of a sensitive value is never written. It returns the
// number of objects it consumed, including tok itself.
func skipDumpJSONSubtree(dec *json.Decoder, tok json.Token) (int, error) {
	delim, ok := tok.(json.Delim)
	if !ok || (delim != '{' && delim != '[') {
		return 0, nil
	}
	objects := 0
	if delim == '{' {
		objects++
	}
	for depth := 1; depth > 0; {
		t, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				return objects, io.ErrUnexpectedEOF
			}
			return objects, err
		}
		if d, ok := t.(json.Delim); ok {
			switch d {
			case '{':
				objects++
				depth++
			case '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}
	return objects, nil
}

// redactDumpFileBounded rewrites a collected file in place with secrets redacted and reads at
// most limit bytes of it, so memory use is bounded regardless of the file size. JSON files
// keep their head (the document structure) and are redacted by key; other files keep their
// tail (the newest log lines) and are redacted as text. It returns the size of the rewritten
// file and whether content was dropped.
func redactDumpFileBounded(path string, limit int64) (written int64, truncated bool, err error) {
	src, info, err := openDumpSource(path)
	if err != nil {
		return 0, false, err
	}
	defer src.Close()
	truncated = info.Size() > limit

	tmpPath := path + ".k2s-redact"
	tmp, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, false, err
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	w := bufio.NewWriter(tmp)
	done := false
	if strings.EqualFold(filepath.Ext(path), ".json") {
		// Two passes over the same bounded input: the first finds name/value pairs with a
		// sensitive name in any member order, the second writes the redacted document.
		sensitiveObjects := scanDumpJSONSensitiveObjects(io.LimitReader(src, limit))
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return 0, false, err
		}
		streamErr := redactDumpJSONStream(io.LimitReader(src, limit), w, sensitiveObjects)
		if streamErr == nil || (truncated && errors.Is(streamErr, io.ErrUnexpectedEOF)) {
			if truncated {
				fmt.Fprintf(w, "\n[... truncated by k2s system dump: only the first %d of %d bytes were kept ...]\n", limit, info.Size())
			}
			done = true
		} else {
			// Not valid JSON: discard the partial output and redact the file as text.
			w.Reset(tmp)
			if err := tmp.Truncate(0); err != nil {
				return 0, false, err
			}
			if _, err := tmp.Seek(0, io.SeekStart); err != nil {
				return 0, false, err
			}
		}
	}
	if !done {
		start := int64(0)
		if truncated {
			start = info.Size() - limit
		}
		if _, err := src.Seek(start, io.SeekStart); err != nil {
			return 0, false, err
		}
		data, err := io.ReadAll(io.LimitReader(src, limit))
		if err != nil {
			return 0, false, err
		}
		if truncated {
			fmt.Fprintf(w, "[... truncated by k2s system dump: only the last %d of %d bytes were kept ...]\n", limit, info.Size())
		}
		_, _ = w.WriteString(redactDumpText(string(data)))
	}
	if err := w.Flush(); err != nil {
		return 0, false, err
	}
	if err := tmp.Close(); err != nil {
		renamed = true // closed; only the file needs removing
		_ = os.Remove(tmpPath)
		return 0, false, err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		renamed = true
		_ = os.Remove(tmpPath)
		return 0, false, err
	}
	renamed = true
	out, err := os.Lstat(path)
	if err != nil {
		return 0, truncated, err
	}
	return out.Size(), truncated, nil
}

// sanitizeDumpName turns an arbitrary name into a safe single path element.
func sanitizeDumpName(name string) string {
	safe := dumpUnsafeName.ReplaceAllString(strings.TrimSpace(name), "_")
	safe = strings.Trim(safe, ".")
	if safe == "" {
		return "unknown"
	}
	return safe
}

// cappedBuffer keeps at most limit bytes and remembers whether output was dropped.
type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newCappedBuffer(limit int) *cappedBuffer {
	return &cappedBuffer{limit: limit}
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	remaining := c.limit - c.buf.Len()
	if remaining <= 0 {
		c.truncated = c.truncated || len(p) > 0
		return len(p), nil
	}
	if len(p) > remaining {
		c.buf.Write(p[:remaining])
		c.truncated = true
		return len(p), nil
	}
	return c.buf.Write(p)
}

func (c *cappedBuffer) String() string {
	return c.buf.String()
}

// openDumpSource opens a regular file without following a final symlink.
func openDumpSource(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, nil, fmt.Errorf("%s is a symbolic link, not collected", path)
		}
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%s is not a regular file, not collected", path)
	}
	return f, info, nil
}

// readDumpTail returns the last maxBytes of a regular file and whether it was truncated.
func readDumpTail(path string, maxBytes int64) ([]byte, bool, error) {
	f, info, err := openDumpSource(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()

	truncated := false
	if info.Size() > maxBytes {
		if _, err := f.Seek(-maxBytes, io.SeekEnd); err != nil {
			return nil, false, err
		}
		truncated = true
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, false, err
	}
	return data, truncated, nil
}

// writeDumpFile writes data with owner-only permissions, creating parent directories.
func writeDumpFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// createDumpZip zips the folder <baseDir>/<rootName> into zipPath (0600, never overwritten).
// The archive keeps <rootName>/ as top-level folder, like Compress-Archive on Windows hosts.
// Only directories and regular files are added; a partial archive is removed on error.
func createDumpZip(baseDir, rootName, zipPath string) (err error) {
	out, err := os.OpenFile(zipPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("creating %s: %w", zipPath, err)
	}
	defer func() {
		if closeErr := out.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(zipPath)
		}
	}()

	zw := zip.NewWriter(out)
	walkErr := filepath.WalkDir(filepath.Join(baseDir, rootName), func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(baseDir, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if entry.IsDir() {
			_, err := zw.CreateHeader(&zip.FileHeader{Name: name + "/", Method: zip.Store})
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		header, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		header.Name = name
		header.Method = zip.Deflate
		w, err := zw.CreateHeader(header)
		if err != nil {
			return err
		}
		f, _, err := openDumpSource(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(w, f)
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	if walkErr != nil {
		_ = zw.Close()
		return fmt.Errorf("writing %s: %w", zipPath, walkErr)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("finalizing %s: %w", zipPath, err)
	}
	return nil
}
