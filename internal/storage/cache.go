package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dgraph-io/badger/v4"
)

const (
	// prefixCNPJCache guarda o CNPJ validado por contact_id do Chatwoot para reutilização
	// entre ciclos/execuções (inclui CNPJ obtido por fallback histórico).
	prefixCNPJCache = "cache:cnpj:"
	// prefixResponsavelCache guarda o mapeamento atendente -> responsável do Kanban
	// (somente matches exatos/confiáveis são persistidos).
	prefixResponsavelCache = "cache:resp:"
)

// CNPJCacheRecord é o CNPJ validado (14 dígitos) associado a um contato do Chatwoot.
type CNPJCacheRecord struct {
	ContactID int       `json:"contact_id"`
	CNPJ      string    `json:"cnpj"`
	Source    string    `json:"source,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ResponsavelCacheRecord é o mapeamento persistido de um nome normalizado de atendente
// para o ID numérico de responsável no Kanban.
type ResponsavelCacheRecord struct {
	NameKey       string    `json:"name_key"`
	ResponsavelID int       `json:"responsavel_id"`
	Tier          string    `json:"tier"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func cnpjCacheKey(contactID int) []byte {
	return []byte(prefixCNPJCache + strconv.Itoa(contactID))
}

func responsavelCacheKey(nameKey string) []byte {
	return []byte(prefixResponsavelCache + nameKey)
}

// GetCNPJCache devolve o CNPJ persistido para o contato (nil, nil quando ausente).
func (s *Store) GetCNPJCache(contactID int) (*CNPJCacheRecord, error) {
	if s == nil || s.db == nil || contactID <= 0 {
		return nil, nil
	}
	var record CNPJCacheRecord
	err := s.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get(cnpjCacheKey(contactID))
		if err != nil {
			return err
		}
		return item.Value(func(val []byte) error {
			return json.Unmarshal(val, &record)
		})
	})
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(record.CNPJ) == "" {
		return nil, nil
	}
	return &record, nil
}

// SaveCNPJCache persiste o CNPJ validado do contato; recusa registros inválidos.
func (s *Store) SaveCNPJCache(record CNPJCacheRecord) error {
	if s == nil || s.db == nil {
		return nil
	}
	record.CNPJ = strings.TrimSpace(record.CNPJ)
	if record.ContactID <= 0 {
		return fmt.Errorf("cnpj cache: contact_id inválido (%d)", record.ContactID)
	}
	if len(record.CNPJ) != 14 {
		return fmt.Errorf("cnpj cache: cnpj inválido (%q)", record.CNPJ)
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = time.Now()
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return s.db.Update(func(txn *badger.Txn) error {
		return txn.Set(cnpjCacheKey(record.ContactID), data)
	})
}

// DeleteCNPJCache remove o CNPJ persistido do contato.
func (s *Store) DeleteCNPJCache(contactID int) error {
	if s == nil || s.db == nil || contactID <= 0 {
		return nil
	}
	return s.db.Update(func(txn *badger.Txn) error {
		return txn.Delete(cnpjCacheKey(contactID))
	})
}

// GetResponsavelCache devolve o mapeamento persistido para o nome (nil, nil quando ausente).
func (s *Store) GetResponsavelCache(nameKey string) (*ResponsavelCacheRecord, error) {
	key := strings.TrimSpace(nameKey)
	if s == nil || s.db == nil || key == "" {
		return nil, nil
	}
	var record ResponsavelCacheRecord
	err := s.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get(responsavelCacheKey(key))
		if err != nil {
			return err
		}
		return item.Value(func(val []byte) error {
			return json.Unmarshal(val, &record)
		})
	})
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if record.ResponsavelID <= 0 {
		return nil, nil
	}
	return &record, nil
}

// SaveResponsavelCache persiste um mapeamento confiável atendente -> responsável.
func (s *Store) SaveResponsavelCache(record ResponsavelCacheRecord) error {
	if s == nil || s.db == nil {
		return nil
	}
	record.NameKey = strings.TrimSpace(record.NameKey)
	if record.NameKey == "" || record.ResponsavelID <= 0 {
		return fmt.Errorf("responsavel cache: registro inválido (%q -> %d)", record.NameKey, record.ResponsavelID)
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = time.Now()
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return s.db.Update(func(txn *badger.Txn) error {
		return txn.Set(responsavelCacheKey(record.NameKey), data)
	})
}
