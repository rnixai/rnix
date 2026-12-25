package config

import (
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// maxDotenvSize is the maximum size of a .env file (1MB).
const maxDotenvSize = 1 << 20

// validEnvNameRe matches safe RNIX_ENV values (alphanumeric, underscore, hyphen).
var validEnvNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// ValidateEnvName checks that name is safe for use as an RNIX_ENV value.
// It rejects empty strings and path-traversal attempts.
func ValidateEnvName(name string) bool {
	return name != "" && validEnvNameRe.MatchString(name)
}

// envKeyRe matches variable names. Anything else on the left of '=' may be part of
// a secret and is never repeated in a message.
var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)

// ParseDotenv parses a .env file from the given reader.
// Supported syntax:
//   - KEY=VALUE (unquoted — value trimmed)
//   - KEY="VALUE" (double-quoted — supports \n, \", \\ escapes)
//   - KEY='VALUE' (single-quoted — literal, no escapes)
//   - quoted values may span lines
//   - KEY= (empty value)
//   - # comment lines and inline comments (outside quotes)
//   - export KEY=VALUE (optional export prefix)
//   - blank lines ignored
//
// Variable interpolation ($VAR) is NOT supported.
// The reader is limited to maxDotenvSize bytes.
//
// A line it cannot read is skipped and reported in problems, which never contain
// file content other than variable names.
func ParseDotenv(r io.Reader) (vars map[string]string, problems []string, err error) {
	data, err := io.ReadAll(io.LimitReader(r, maxDotenvSize))
	if err != nil {
		return nil, nil, fmt.Errorf("dotenv read: %w", err)
	}
	text := strings.TrimPrefix(string(data), "\xef\xbb\xbf")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	vars = make(map[string]string)

	for lineNum := 1; text != ""; {
		line, after, _ := strings.Cut(text, "\n")
		start := lineNum
		lineNum++

		entry := strings.TrimSpace(line)
		if entry == "" || strings.HasPrefix(entry, "#") {
			text = after
			continue
		}
		key, raw, ok := strings.Cut(line, "=")
		if !ok {
			problems = append(problems, fmt.Sprintf("line %d: no '='", start))
			text = after
			continue
		}
		key = strings.TrimSpace(key)
		if name, ok := strings.CutPrefix(key, "export "); ok {
			key = strings.TrimSpace(name)
		}
		if !envKeyRe.MatchString(key) {
			problems = append(problems, fmt.Sprintf("line %d: no valid variable name before '='", start))
			text = after
			continue
		}

		raw = strings.TrimSpace(raw)
		if raw == "" || raw[0] != '"' && raw[0] != '\'' {
			vars[key] = parseUnquoted(raw)
			text = after
			continue
		}
		// A quoted value may end on a later line.
		quoted := text[strings.IndexByte(text, '=')+1:]
		quoted = quoted[strings.IndexByte(quoted, raw[0]):]
		val, n, perr := parseQuoted(quoted)
		if perr != nil {
			problems = append(problems, fmt.Sprintf("line %d (%s): %v", start, key, perr))
			text = after
			continue
		}
		vars[key] = val
		lineNum += strings.Count(quoted[:n], "\n")
		_, text, _ = strings.Cut(quoted[n:], "\n")
	}
	return vars, problems, nil
}

// parseQuoted parses the quoted value that s starts with and returns it with the
// length it takes up, quotes included. Double quotes support escape sequences,
// single quotes are literal.
func parseQuoted(s string) (string, int, error) {
	quote := s[0]
	var sb strings.Builder
	for i := 1; i < len(s); i++ {
		ch := s[i]
		if ch == quote {
			tail, _, _ := strings.Cut(s[i+1:], "\n")
			tail = strings.TrimSpace(tail)
			if tail != "" && !strings.HasPrefix(tail, "#") {
				return "", 0, errors.New("unexpected content after the closing quote")
			}
			return sb.String(), i + 1, nil
		}
		if quote == '"' && ch == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case 'n':
				sb.WriteByte('\n')
			case 't':
				sb.WriteByte('\t')
			case '"', '\\':
				sb.WriteByte(s[i])
			default:
				sb.WriteByte('\\')
				sb.WriteByte(s[i])
			}
			continue
		}
		sb.WriteByte(ch)
	}
	return "", 0, errors.New("the closing quote is missing")
}

// parseUnquoted returns the value with trailing comments and whitespace stripped.
func parseUnquoted(raw string) string {
	// Strip inline comment (space + #)
	if idx := strings.Index(raw, " #"); idx >= 0 {
		raw = raw[:idx]
	}
	return strings.TrimRight(raw, " \t")
}

// LoadDotenvFile reads and parses a .env file. Lines it cannot read are logged and
// skipped: one of them must not keep a whole project from working.
// Returns (nil, nil) if the file does not exist.
func LoadDotenvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	vars, problems, err := ParseDotenv(f)
	for _, p := range problems {
		log.Printf("[config] warning: %s: %s; skipped", path, p)
	}
	return vars, err
}

// LoadDotenvDir loads .env files from dir in priority order:
//
//	.env → .env.local → .env.{rnixEnv} → .env.{rnixEnv}.local
//
// Later files override earlier values. rnixEnv defaults to "development" if empty.
// Returns only the variables defined in the .env files (not os.Environ).
func LoadDotenvDir(dir string, rnixEnv string) (map[string]string, error) {
	if rnixEnv == "" {
		rnixEnv = "development"
	}
	if !ValidateEnvName(rnixEnv) {
		return nil, fmt.Errorf("invalid RNIX_ENV value: %q", rnixEnv)
	}

	files := []string{
		filepath.Join(dir, ".env"),
		filepath.Join(dir, ".env.local"),
		filepath.Join(dir, ".env."+rnixEnv),
		filepath.Join(dir, ".env."+rnixEnv+".local"),
	}

	merged := make(map[string]string)
	for _, path := range files {
		vars, err := LoadDotenvFile(path)
		if err != nil {
			return nil, fmt.Errorf("loading %s: %w", path, err)
		}
		maps.Copy(merged, vars)
	}

	if len(merged) == 0 {
		return nil, nil
	}
	return merged, nil
}

// NewEnvLookup returns a lookup function that checks dotenvVars first,
// then falls back to os.Getenv. If dotenvVars is nil, returns os.Getenv directly.
func NewEnvLookup(dotenvVars map[string]string) func(string) string {
	if dotenvVars == nil {
		return os.Getenv
	}
	return func(key string) string {
		if v, ok := dotenvVars[key]; ok {
			return v
		}
		return os.Getenv(key)
	}
}
