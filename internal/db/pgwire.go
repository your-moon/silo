package db

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// pgConn is the smallest Postgres client the engine control needs: the simple query protocol over TCP with
// trust, cleartext, md5 and SCRAM-SHA-256 login. It reads every value as text. No pool, no TLS (the engine
// listens on loopback and the docker bridge only).
type pgConn struct {
	c net.Conn
	r *bufio.Reader
}

// pgError is an ErrorResponse of the server.
type pgError struct{ Code, Message string }

func (e *pgError) Error() string { return "postgres " + e.Code + ": " + e.Message }

func pgConnect(ctx context.Context, addr, user, password, database string) (*pgConn, error) {
	d := net.Dialer{Timeout: 3 * time.Second}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		c.SetDeadline(dl)
	} else {
		c.SetDeadline(time.Now().Add(2 * time.Minute))
	}
	p := &pgConn{c: c, r: bufio.NewReader(c)}
	if err := p.startup(user, password, database); err != nil {
		c.Close()
		return nil, err
	}
	return p, nil
}

func (p *pgConn) Close() error {
	p.c.Write([]byte{'X', 0, 0, 0, 4})
	return p.c.Close()
}

func (p *pgConn) send(typ byte, body []byte) error {
	buf := make([]byte, 0, len(body)+5)
	if typ != 0 {
		buf = append(buf, typ)
	}
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(body)+4))
	buf = append(buf, body...)
	_, err := p.c.Write(buf)
	return err
}

func (p *pgConn) recv() (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(p.r, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(h[1:]) - 4
	if n > 64<<20 {
		return 0, nil, fmt.Errorf("postgres message of %d bytes", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(p.r, b); err != nil {
		return 0, nil, err
	}
	return h[0], b, nil
}

func parseErr(b []byte) *pgError {
	e := &pgError{}
	for len(b) > 1 {
		f := b[0]
		end := 1
		for end < len(b) && b[end] != 0 {
			end++
		}
		v := string(b[1:end])
		switch f {
		case 'C':
			e.Code = v
		case 'M':
			e.Message = v
		}
		if end+1 > len(b) {
			break
		}
		b = b[end+1:]
	}
	return e
}

func (p *pgConn) startup(user, password, database string) error {
	var body []byte
	body = binary.BigEndian.AppendUint32(body, 196608)
	for _, kv := range [][2]string{{"user", user}, {"database", database}, {"client_encoding", "UTF8"}, {"application_name", "silo-db"}} {
		body = append(body, kv[0]...)
		body = append(body, 0)
		body = append(body, kv[1]...)
		body = append(body, 0)
	}
	body = append(body, 0)
	if err := p.send(0, body); err != nil {
		return err
	}
	var scram *scramState
	for {
		t, b, err := p.recv()
		if err != nil {
			return err
		}
		switch t {
		case 'E':
			return parseErr(b)
		case 'Z':
			return nil
		case 'R':
			if len(b) < 4 {
				return errors.New("short authentication message")
			}
			switch code := binary.BigEndian.Uint32(b); code {
			case 0: // ok
			case 3:
				if err := p.send('p', append([]byte(password), 0)); err != nil {
					return err
				}
			case 5:
				if len(b) < 8 {
					return errors.New("short md5 salt")
				}
				in := md5.Sum([]byte(password + user))
				out := md5.Sum(append([]byte(hex.EncodeToString(in[:])), b[4:8]...))
				if err := p.send('p', append([]byte("md5"+hex.EncodeToString(out[:])), 0)); err != nil {
					return err
				}
			case 10:
				if !strings.Contains(string(b[4:]), "SCRAM-SHA-256") {
					return fmt.Errorf("server offers no SCRAM-SHA-256: %q", b[4:])
				}
				scram = newScram(password)
				first := scram.clientFirst()
				body := append([]byte("SCRAM-SHA-256"), 0)
				body = binary.BigEndian.AppendUint32(body, uint32(len(first)))
				body = append(body, first...)
				if err := p.send('p', body); err != nil {
					return err
				}
			case 11:
				if scram == nil {
					return errors.New("unexpected SASL continue")
				}
				final, err := scram.clientFinal(string(b[4:]))
				if err != nil {
					return err
				}
				if err := p.send('p', []byte(final)); err != nil {
					return err
				}
			case 12:
				if scram == nil {
					return errors.New("unexpected SASL final")
				}
				if err := scram.verify(string(b[4:])); err != nil {
					return err
				}
			default:
				return fmt.Errorf("unsupported authentication method %d", code)
			}
		}
	}
}

// Query runs one simple-protocol statement and returns its rows as text (NULL is "").
func (p *pgConn) Query(sql string) ([][]string, error) {
	if err := p.send('Q', append([]byte(sql), 0)); err != nil {
		return nil, err
	}
	var rows [][]string
	var qerr error
	for {
		t, b, err := p.recv()
		if err != nil {
			return nil, err
		}
		switch t {
		case 'D':
			if len(b) < 2 {
				return nil, errors.New("short data row")
			}
			n := int(binary.BigEndian.Uint16(b))
			b = b[2:]
			row := make([]string, 0, n)
			for i := 0; i < n; i++ {
				if len(b) < 4 {
					return nil, errors.New("short data row")
				}
				l := int32(binary.BigEndian.Uint32(b))
				b = b[4:]
				if l < 0 {
					row = append(row, "")
					continue
				}
				if int(l) > len(b) {
					return nil, errors.New("short data row")
				}
				row = append(row, string(b[:l]))
				b = b[l:]
			}
			rows = append(rows, row)
		case 'E':
			qerr = parseErr(b)
		case 'Z':
			return rows, qerr
		}
	}
}

// Exec is Query for a statement with no rows.
func (p *pgConn) Exec(sql string) error {
	_, err := p.Query(sql)
	return err
}

// quoteLit is a SQL string literal (standard_conforming_strings is on by default).
func quoteLit(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func atoi64(s string) int64 { n, _ := strconv.ParseInt(s, 10, 64); return n }

type scramState struct {
	user, password, nonce, firstBare, serverFirst, finalNoProof string
	salted                                                      []byte
}

func newScram(password string) *scramState {
	b := make([]byte, 18)
	rand.Read(b)
	return &scramState{password: password, nonce: base64.StdEncoding.EncodeToString(b)}
}

func (s *scramState) clientFirst() []byte {
	s.firstBare = "n=" + s.user + ",r=" + s.nonce
	return []byte("n,," + s.firstBare)
}

func hmac256(key []byte, msg string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(msg))
	return h.Sum(nil)
}

func (s *scramState) clientFinal(serverFirst string) (string, error) {
	s.serverFirst = serverFirst
	var salt []byte
	var iter int
	var rnonce string
	for _, part := range strings.Split(serverFirst, ",") {
		switch {
		case strings.HasPrefix(part, "r="):
			rnonce = part[2:]
		case strings.HasPrefix(part, "s="):
			var err error
			if salt, err = base64.StdEncoding.DecodeString(part[2:]); err != nil {
				return "", err
			}
		case strings.HasPrefix(part, "i="):
			iter, _ = strconv.Atoi(part[2:])
		}
	}
	if !strings.HasPrefix(rnonce, s.nonce) || len(salt) == 0 || iter <= 0 {
		return "", errors.New("bad SCRAM server-first message")
	}
	salted, err := pbkdf2.Key(sha256.New, s.password, salt, iter, 32)
	if err != nil {
		return "", err
	}
	s.salted = salted
	clientKey := hmac256(salted, "Client Key")
	stored := sha256.Sum256(clientKey)
	s.finalNoProof = "c=biws,r=" + rnonce
	authMsg := s.firstBare + "," + serverFirst + "," + s.finalNoProof
	sig := hmac256(stored[:], authMsg)
	proof := make([]byte, len(clientKey))
	for i := range proof {
		proof[i] = clientKey[i] ^ sig[i]
	}
	return s.finalNoProof + ",p=" + base64.StdEncoding.EncodeToString(proof), nil
}

func (s *scramState) verify(serverFinal string) error {
	want := base64.StdEncoding.EncodeToString(hmac256(hmac256(s.salted, "Server Key"), s.firstBare+","+s.serverFirst+","+s.finalNoProof))
	if serverFinal != "v="+want {
		return errors.New("SCRAM server signature mismatch")
	}
	return nil
}
