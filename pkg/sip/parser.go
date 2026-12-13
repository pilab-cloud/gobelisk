package sip

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// ErrInvalidHeader is returned when a SIP message has an invalid header.
var ErrInvalidHeader = errors.New("invalid header")

// HeaderLine preserves an individual SIP header line in arrival order,
// including repeated headers such as Via, Route, or Record-Route.
type HeaderLine struct {
	Name  string
	Value string
}

// RawMessage represents a parsed SIP message.
type RawMessage struct {
	Method      string            // Request method for requests, empty for responses
	Target      string            // Request target for requests
	URI         string            // Request URI for requests, empty for responses
	SipVersion  string            // SIP version
	StatusCode  int               // Status code for responses, 0 for requests
	StatusDesc  string            // Status description for responses, empty for requests
	Headers     map[string]string // SIP headers (single/last value by header name)
	HeaderLines []HeaderLine      // All parsed headers in order, preserving duplicates
	Body        string            // SIP message body
	Raw         []byte            // Optional raw datagram/message bytes for lazy scanning
}

// HeaderValues returns all header values matching name (case-insensitive) in
// arrival order. Falls back to Headers if HeaderLines is empty.
func (rm *RawMessage) HeaderValues(name string) []string {
	if rm == nil || name == "" {
		return nil
	}
	if len(rm.HeaderLines) > 0 {
		var out []string
		for _, hl := range rm.HeaderLines {
			if strings.EqualFold(hl.Name, name) {
				out = append(out, hl.Value)
			}
		}
		return out
	}
	if v, ok := rm.Headers[name]; ok {
		return []string{v}
	}
	for k, v := range rm.Headers {
		if strings.EqualFold(k, name) {
			return []string{v}
		}
	}
	return nil
}

// UnmarshalBytes parses a raw SIP message into a RawMessage struct.
func UnmarshalBytes(rm *RawMessage, bb []byte) error {
	if dumpPackets {
		fmt.Println(string(bb))
	}
	rm.Raw = bb
	return Unmarshal(rm, bytes.NewReader(bb))
}

// Unmarshal parses a raw SIP message into a RawMessage struct.
func Unmarshal(rm *RawMessage, r io.Reader) error {
	var scanner *bufio.Scanner

	// Dump packets to stdout
	if dumpPackets {
		var bb bytes.Buffer
		_, _ = io.Copy(&bb, r)
		br := bytes.NewReader(bb.Bytes())

		fmt.Println(bb.String())

		scanner = bufio.NewScanner(br)
	} else {
		scanner = bufio.NewScanner(r)
	}

	// Read the headers
	readBody := false
	var bodyBuffer bytes.Buffer
	var lastHeaderKey string

	// Initialize the headers when nil
	if rm.Headers == nil {
		rm.Headers = make(map[string]string)
	}
	rm.HeaderLines = rm.HeaderLines[:0]

	// Read the SIP start line
	if scanner.Scan() {
		messageHeader := scanner.Text()
		if err := readHeader(messageHeader, rm); err != nil {
			return fmt.Errorf("sip.Unmarshal: %w", err)
		}
	} else {
		return fmt.Errorf("sip.Unmarshal: %w", scanner.Err())
	}

	// Start reading line-by-line
	for scanner.Scan() {
		line := scanner.Text()

		// If the line is empty, we've reached the end of the headers
		if line == "" {
			readBody = true
			continue
		}

		// Read the message body
		if !readBody {
			// Handle header folding (continuation lines starting with whitespace)
			if (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) && lastHeaderKey != "" {
				trimmed := strings.TrimSpace(line)
				rm.Headers[lastHeaderKey] += trimmed
				if n := len(rm.HeaderLines); n > 0 {
					rm.HeaderLines[n-1].Value += trimmed
				}
				continue
			}
			// Headers
			parts := strings.SplitN(line, ":", 2)

			if len(parts) == 2 {
				key := strings.TrimSpace(parts[0])
				value := strings.TrimSpace(parts[1])
				rm.Headers[key] = value
				rm.HeaderLines = append(rm.HeaderLines, HeaderLine{Name: key, Value: value})
				lastHeaderKey = key
			}
		} else {
			// Body
			bodyBuffer.WriteString(line + "\n")
		}
	}

	// Check for errors
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("error reading SIP message: %w", err)
	}

	// Parse the body
	rm.Body = bodyBuffer.String()

	return nil
}

// ScanHeaders scans raw SIP message bytes lazily and returns only values for
// headers matching name (case-insensitive), without allocating for unrelated
// headers or the body.
func ScanHeaders(raw []byte, name string) []string {
	if len(raw) == 0 || name == "" {
		return nil
	}
	// Skip the start line.
	idx := bytes.IndexByte(raw, '\n')
	if idx < 0 {
		return nil
	}
	pos := idx + 1

	var values []string
	matchingLast := false

	for pos < len(raw) {
		nl := bytes.IndexByte(raw[pos:], '\n')
		var line []byte
		if nl < 0 {
			line = raw[pos:]
			pos = len(raw)
		} else {
			line = raw[pos : pos+nl]
			pos += nl + 1
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			break // end of SIP headers
		}
		if line[0] == ' ' || line[0] == '\t' {
			if matchingLast && len(values) > 0 {
				values[len(values)-1] += strings.TrimSpace(string(line))
			}
			continue
		}
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 {
			matchingLast = false
			continue
		}
		hdrName := bytes.TrimSpace(line[:colon])
		if len(hdrName) == len(name) && strings.EqualFold(string(hdrName), name) {
			val := strings.TrimSpace(string(line[colon+1:]))
			values = append(values, val)
			matchingLast = true
		} else {
			matchingLast = false
		}
	}
	return values
}

// ScanHeader scans raw SIP message bytes for the first value matching name.
func ScanHeader(raw []byte, name string) string {
	vals := ScanHeaders(raw, name)
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

// readHeader parses the SIP start line without per-packet regex compilation.
func readHeader(message string, raw *RawMessage) error {
	if strings.HasPrefix(message, "SIP/") {
		// Response: SIP/<major>.<minor> <3-digit code> <reason>
		parts := strings.SplitN(message, " ", 3)
		if len(parts) != 3 || !isSIPVersion(parts[0]) || len(parts[1]) != 3 || parts[2] == "" {
			return ErrInvalidHeader
		}
		statusCode, err := strconv.Atoi(parts[1])
		if err != nil {
			return fmt.Errorf("invalid status code: %w", err)
		}
		raw.SipVersion = parts[0]
		raw.StatusCode = statusCode
		raw.StatusDesc = parts[2]
		return nil
	}

	// Request: <METHOD> <TARGET> SIP/<major>.<minor>
	firstSpace := strings.IndexByte(message, ' ')
	lastSpace := strings.LastIndexByte(message, ' ')
	if firstSpace <= 0 || lastSpace <= firstSpace+1 || lastSpace+1 >= len(message) {
		return ErrInvalidHeader
	}
	method := message[:firstSpace]
	target := message[firstSpace+1 : lastSpace]
	version := message[lastSpace+1:]
	if !isWordToken(method) || !isSIPVersion(version) {
		return ErrInvalidHeader
	}
	raw.Method = method
	raw.Target = target
	raw.URI = target
	raw.SipVersion = version
	return nil
}

func isSIPVersion(v string) bool {
	return len(v) == 7 && v[:4] == "SIP/" && v[4] >= '0' && v[4] <= '9' && v[5] == '.' && v[6] >= '0' && v[6] <= '9'
}

func isWordToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isWord := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
		if !isWord {
			return false
		}
	}
	return true
}
