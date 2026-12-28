package kcc

import (
	"crypto/sha256"
	"fmt"
)

// TokenDigest uses the compiler's own translation checks and token boundaries.
// A zero byte cannot occur in a valid token. Separators preserve distinctions
// like "+ +" vs "++" even when whitespace and comments are irrelevant.
func TokenDigest(source []byte) (sum [sha256.Size]byte, err error) {
	if len(source) > MaxSourceBytes {
		return sum, fmt.Errorf("%w: source exceeds 1 MiB", ErrUnsupported)
	}
	defer func() {
		if v := recover(); v != nil {
			if e, ok := v.(parseError); ok {
				err = fmt.Errorf("%w: %v", ErrUnsupported, e.error)
				return
			}
			panic(v)
		}
	}()
	var l lexer
	l.start(source)
	h := sha256.New()
	var buf [4096]byte
	b := buf[:0]
	for {
		_, n := l.scan()
		if n == 0 {
			break
		}
		if len(b)+n+1 > cap(b) {
			h.Write(b)
			b = b[:0]
		}
		b = append(b, l.src[l.offset-n:l.offset]...)
		b = append(b, 0)
	}
	h.Write(b)
	h.Sum(sum[:0])
	return sum, nil
}
