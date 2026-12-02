package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

// The work board keeps its data where the JS host kept it (godbot.sqlite3, now
// godbot.db): the records collections of src/host/store.js and the board_* tables of
// work-board-index.js, work-board-lifecycle.js and work-board-comment-store.js. The
// board code is a port of those modules; inside a board transaction a refusal or a
// store failure unwinds the transaction the way a JS throw did (boardThrow, caught
// by transact), so a refused action leaves nothing half-written.

// boardThrow carries an error out of a board transaction.
type boardThrow struct{ err error }

// throw ends the running board operation with err.
func throw(err error) { panic(boardThrow{err}) }

// throwRefused, throwCode end it with a team channel code.
func throwRefused(message string)    { throw(refusal{"bot/refused", message}) }
func throwCode(code, message string) { throw(refusal{code, message}) }

// catch runs fn and returns the error it threw.
func catch(fn func()) (err error) {
	defer func() {
		if p := recover(); p != nil {
			if t, ok := p.(boardThrow); ok {
				err = t.err
				return
			}
			panic(p)
		}
	}()
	fn()
	return nil
}

// must throws a store failure.
func must(err error) {
	if err != nil {
		throw(err)
	}
}

// btx is one board transaction on godbot.db.
type btx struct {
	ctx context.Context
	tx  *sql.Tx
	// after runs once the transaction committed.
	after []func()
}

// transact runs fn in an IMMEDIATE transaction of the main database.
func (b *board) transact(fn func(t *btx)) error {
	ctx := context.WithoutCancel(b.r.ctx)
	tx, err := b.r.home.Main.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	t := &btx{ctx: ctx, tx: tx}
	if err := catch(func() { fn(t) }); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, f := range t.after {
		f()
	}
	return nil
}

// then runs f after the transaction commits.
func (t *btx) then(f func()) { t.after = append(t.after, f) }

func (t *btx) exec(query string, args ...any) sql.Result {
	result, err := t.tx.ExecContext(t.ctx, query, args...)
	must(err)
	return result
}

// rows reads every row of a query as column → value maps (TEXT as string,
// INTEGER as int64, NULL as nil).
func (t *btx) rows(query string, args ...any) []object {
	rows, err := t.tx.QueryContext(t.ctx, query, args...)
	must(err)
	defer rows.Close()
	out, err := scanObjects(rows)
	must(err)
	return out
}

func (t *btx) row(query string, args ...any) object {
	list := t.rows(query, args...)
	if len(list) == 0 {
		return nil
	}
	return list[0]
}

func scanObjects(rows *sql.Rows) ([]object, error) {
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []object
	for rows.Next() {
		values := make([]any, len(columns))
		ptrs := make([]any, len(columns))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := object{}
		for i, column := range columns {
			switch v := values[i].(type) {
			case []byte:
				row[column] = string(v)
			default:
				row[column] = v
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// --- records (src/host/store.js) -------------------------------------------------

// decodeRecord is store.js decode: the stored object with its seq.
func decodeRecord(data string, seq any) object {
	var row object
	if json.Unmarshal([]byte(data), &row) != nil || row == nil {
		return nil
	}
	if n, ok := integer(seq); ok {
		row["seq"] = n
	}
	return row
}

func (t *btx) get(collection, id string) object {
	if id == "" {
		return nil
	}
	row := t.row("SELECT data, seq FROM records WHERE collection = ? AND id = ?", collection, id)
	if row == nil {
		return nil
	}
	return decodeRecord(str(row["data"]), row["seq"])
}

func (t *btx) require(collection, id string) object {
	row := t.get(collection, id)
	if row == nil {
		throw(errors.New("Unknown " + collection + ": " + id))
	}
	return row
}

func (t *btx) all(collection string) []object {
	var out []object
	for _, row := range t.rows("SELECT data, seq FROM records WHERE collection = ? ORDER BY seq", collection) {
		if record := decodeRecord(str(row["data"]), row["seq"]); record != nil {
			out = append(out, record)
		}
	}
	return out
}

func (t *btx) forRun(collection, runID string) []object {
	var out []object
	for _, row := range t.rows("SELECT data, seq FROM records WHERE collection = ? AND json_extract(data,'$.runId') = ? ORDER BY seq", collection, runID) {
		if record := decodeRecord(str(row["data"]), row["seq"]); record != nil {
			out = append(out, record)
		}
	}
	return out
}

// put writes a whole record (store.js put): the stored data is the object as
// given, an earlier read's seq included.
func (t *btx) put(collection string, row object) object {
	id := str(row["id"])
	t.exec("INSERT INTO records(collection,id,data) VALUES(?,?,?) ON CONFLICT(collection,id) DO UPDATE SET data=excluded.data",
		collection, id, string(jsonText(row)))
	return t.get(collection, id)
}

// update merges patch into a record (store.js update).
func (t *btx) update(collection, id string, patch object) object {
	row := t.require(collection, id)
	for key, value := range patch {
		row[key] = value
	}
	return t.put(collection, row)
}

func (t *btx) remove(collection, id string) {
	t.exec("DELETE FROM records WHERE collection = ? AND id = ?", collection, id)
}

// --- values --------------------------------------------------------------------

// jsonText is JSON.stringify: no HTML escaping, nil maps and slices as given.
func jsonText(value any) []byte {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		throw(err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// parseObject reads a stored JSON object; nil when absent or unreadable.
func parseObject(text any) object {
	s, ok := text.(string)
	if !ok || s == "" {
		return nil
	}
	var out object
	if json.Unmarshal([]byte(s), &out) != nil {
		return nil
	}
	return out
}

// clone copies a JSON value deeply.
func cloneValue[T any](value T) T {
	var out T
	data, err := json.Marshal(value)
	if err == nil {
		_ = json.Unmarshal(data, &out)
	}
	return out
}

// plainNumbers turns the json.Number values of a request into float64, as a
// parsed JavaScript request has them.
func plainNumbers(value any) any {
	switch v := value.(type) {
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return v.String()
		}
		return f
	case map[string]any:
		for key, item := range v {
			v[key] = plainNumbers(item)
		}
		return v
	case []any:
		for i, item := range v {
			v[i] = plainNumbers(item)
		}
		return v
	}
	return value
}

// num reads a JSON number as an integer (0 when absent).
func num(value any) int64 {
	n, _ := integer(value)
	return n
}

// isSafeInt is Number.isSafeInteger.
func isSafeInt(value any) bool {
	switch v := value.(type) {
	case float64:
		return v == math.Trunc(v) && math.Abs(v) <= 1<<53-1
	case int64, int:
		return true
	case json.Number:
		_, err := v.Int64()
		return err == nil
	}
	return false
}

// textField is work-board.js textField: a trimmed string cut to max UTF-16 units.
func textField(value any, max int) string {
	s, ok := value.(string)
	if !ok {
		return ""
	}
	return utf16Head(strings.TrimSpace(s), max)
}

// utf16Head is the start of a text, at most n UTF-16 units.
func utf16Head(text string, n int) string {
	units := utf16.Encode([]rune(text))
	if len(units) <= n {
		return text
	}
	return string(utf16.Decode(units[:n]))
}

// fingerprint is the SHA-256 of a request with object keys sorted (work-board.js).
func fingerprint(value any) string {
	sum := sha256.Sum256(canonicalJSON(value))
	return hex.EncodeToString(sum[:])
}

func canonicalJSON(value any) []byte {
	switch v := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		var buf bytes.Buffer
		buf.WriteByte('{')
		first := true
		for _, key := range keys {
			if !first {
				buf.WriteByte(',')
			}
			first = false
			buf.Write(jsonText(key))
			buf.WriteByte(':')
			buf.Write(canonicalJSON(v[key]))
		}
		buf.WriteByte('}')
		return buf.Bytes()
	case []any:
		var buf bytes.Buffer
		buf.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(canonicalJSON(item))
		}
		buf.WriteByte(']')
		return buf.Bytes()
	}
	return jsonText(value)
}

// cardID names a card (GB-<number>).
func cardID(n int64) string { return "GB-" + strconv.FormatInt(n, 10) }

// cardNumber reads GB-<number>; 0 when it is not one.
func cardNumber(id string) int64 {
	if !boardIDPattern.MatchString(id) {
		return 0
	}
	n, _ := strconv.ParseInt(id[3:], 10, 64)
	return n
}

// keys of an object, sorted.
func sortedKeysOf(m object) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func uniqueSorted(values []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, v := range values {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

func anyStrings(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

func millisOf(value any) int64 {
	switch v := value.(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case string:
		if at, err := parseISO(v); err == nil {
			return at
		}
	}
	return 0
}
