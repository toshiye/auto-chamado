package erp

import (
	"errors"
	"fmt"
	"io"
	"testing"
)

// timeoutErr simula um net.Error de timeout para o classificador de retry.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return false }

// TestIsTransientNetworkError garante que apenas falhas de rede realmente
// transitórias disparam nova tentativa, evitando retry de erros permanentes.
func TestIsTransientNetworkError(t *testing.T) {
	transient := []error{
		io.ErrUnexpectedEOF,
		fmt.Errorf("read tcp 127.0.0.1: read: connection reset by peer"),
		fmt.Errorf("dial tcp: connect: connection refused"),
		timeoutErr{},
		fmt.Errorf("requisição interceptada: %w", timeoutErr{}),
	}
	for _, err := range transient {
		if !isTransientNetworkError(err) {
			t.Errorf("esperava erro transitório para %v", err)
		}
	}

	permanentes := []error{
		nil,
		errors.New("boom"),
		errors.New("status 400"),
	}
	for _, err := range permanentes {
		if isTransientNetworkError(err) {
			t.Errorf("não esperava erro transitório para %v", err)
		}
	}
}
