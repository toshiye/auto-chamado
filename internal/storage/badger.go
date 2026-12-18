package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/dgraph-io/badger/v4"
)

const (
	keySyncState   = "meta:sync_state"
	prefixTicket   = "ticket:"
	prefixChatwoot = "idx:cw:"
	prefixERPIndex = "idx:erp:"
)

// SyncState registra o histórico da última execução da cron ou ciclo manual.
type SyncState struct {
	LastSuccessAt    time.Time `json:"last_success_at"`
	LastRunAt        time.Time `json:"last_run_at"`
	LastStatus       string    `json:"last_status"` // "SUCESSO", "ERRO", "EM_ANDAMENTO"
	LastErrorMessage string    `json:"last_error_message,omitempty"`
	LastCreatedCount int       `json:"last_created_count"`
	LastUpdatedCount int       `json:"last_updated_count"`
	LastSkippedCount int       `json:"last_skipped_count"`
}

// DepartmentSLA representa a passagem de um chamado por um departamento específico.
type DepartmentSLA struct {
	Department         string     `json:"department"`
	AgentID            int        `json:"agent_id"`
	AgentName          string     `json:"agent_name"`
	EnteredAt          time.Time  `json:"entered_at"`
	FirstResponseAt    *time.Time `json:"first_response_at,omitempty"`
	ExitedAt           *time.Time `json:"exited_at,omitempty"`
	FirstResponseSecs  int64      `json:"first_response_secs"`
	RetentionSecs      int64      `json:"retention_secs"`
	TransferredNoReply bool       `json:"transferred_no_reply"`
}

// TicketRecord mantém o estado consolidado de cada conversa para Upsert e economia de tokens.
type TicketRecord struct {
	ChatwootID         int             `json:"chatwoot_id"`
	ERPTicketID        int             `json:"erp_ticket_id"`
	CNPJ               string          `json:"cnpj"`
	CodigoCliente      string          `json:"codigo_cliente"`
	Status             string          `json:"status"` // "ABERTO", "PENDENTE", "RESOLVIDO"
	ChatwootUpdatedAt  int64           `json:"chatwoot_updated_at"`
	ContentHash        string          `json:"content_hash"`
	NomePessoaAtendida string          `json:"nome_pessoa_atendida"`
	Descricao          string          `json:"descricao"`
	Motivo             string          `json:"motivo"`
	Motivos            []string        `json:"motivos"`
	Assuntos           json.RawMessage `json:"assuntos"`
	Rede               *string         `json:"rede,omitempty"`
	SLATimeline        []DepartmentSLA `json:"sla_timeline"`
	// AtendenteResponsavelID guarda o último ID de responsável resolvido/enviado ao ERP,
	// base para detectar correções de dono (PATCH_CORRECAO_DONO) sem reconsultar o ERP.
	AtendenteResponsavelID int       `json:"atendente_responsavel_id,omitempty"`
	SyncedAt               time.Time `json:"synced_at"`
	// Attempts conta as tentativas de processamento malsucedidas consecutivas e
	// alimenta o backoff do cache negativo (evita gastar LLM/ERP a cada ciclo).
	Attempts int `json:"attempts,omitempty"`
	// LastError guarda a última mensagem de falha para diagnóstico e retomada.
	LastError string `json:"last_error,omitempty"`
	// LastAttemptAt registra quando a última tentativa falhou (base do backoff).
	LastAttemptAt *time.Time `json:"last_attempt_at,omitempty"`
}

// Store encapsula o acesso concorrente e transacional ao BadgerDB.
type Store struct {
	db *badger.DB
}

// Open inicializa o banco BadgerDB no diretório configurado.
func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Clean(dbPath), 0755); err != nil {
		return nil, fmt.Errorf("falha ao criar diretório do banco %q: %w", dbPath, err)
	}

	opts := badger.DefaultOptions(dbPath).
		WithLoggingLevel(badger.WARNING)

	db, err := badger.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("falha ao abrir BadgerDB em %q: %w", dbPath, err)
	}

	return &Store{db: db}, nil
}

// Close encerra o banco de forma segura liberando locks em disco.
func (s *Store) Close() error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

// RunGC executa a coleta de lixo do value log do BadgerDB.
func (s *Store) RunGC() {
	_ = s.db.RunValueLogGC(0.5)
}

// GetSyncState recupera os metadados da última execução registrada.
func (s *Store) GetSyncState() (*SyncState, error) {
	var state SyncState
	err := s.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(keySyncState))
		if err != nil {
			return err
		}
		return item.Value(func(val []byte) error {
			return json.Unmarshal(val, &state)
		})
	})

	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &state, nil
}

// SaveSyncState persiste o status da execução atual.
func (s *Store) SaveSyncState(state SyncState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return s.db.Update(func(txn *badger.Txn) error {
		return txn.Set([]byte(keySyncState), data)
	})
}

// GetTicket recupera um chamado previamente processado pelo ID do Chatwoot.
func (s *Store) GetTicket(chatwootID int) (*TicketRecord, error) {
	var rec TicketRecord
	key := fmt.Sprintf("%s%d", prefixTicket, chatwootID)

	err := s.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(key))
		if err != nil {
			return err
		}
		return item.Value(func(val []byte) error {
			return json.Unmarshal(val, &rec)
		})
	})

	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// SaveTicket grava ou atualiza o registro completo de um chamado no BadgerDB,
// mantendo o mapeamento Chatwoot <-> ERP sincronizado em ambos os sentidos.
func (s *Store) SaveTicket(rec TicketRecord) error {
	rec.SyncedAt = time.Now()
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}

	key := []byte(fmt.Sprintf("%s%d", prefixTicket, rec.ChatwootID))
	idxKey := []byte(fmt.Sprintf("%s%d", prefixChatwoot, rec.ChatwootID))

	return s.db.Update(func(txn *badger.Txn) error {
		previousERPID, err := readIntValue(txn, key, func(val []byte) (int, error) {
			var prev TicketRecord
			if err := json.Unmarshal(val, &prev); err != nil {
				return 0, err
			}
			return prev.ERPTicketID, nil
		})
		if err != nil {
			return err
		}

		if err := txn.Set(key, data); err != nil {
			return err
		}
		if err := txn.Set(idxKey, []byte(strconv.Itoa(rec.ERPTicketID))); err != nil {
			return err
		}

		// Remove o índice reverso antigo quando o atendimento do ERP mudou de identificador.
		if previousERPID > 0 && previousERPID != rec.ERPTicketID {
			oldReverse := []byte(fmt.Sprintf("%s%d", prefixERPIndex, previousERPID))
			if err := txn.Delete(oldReverse); err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
				return err
			}
		}
		if rec.ERPTicketID > 0 {
			reverseKey := []byte(fmt.Sprintf("%s%d", prefixERPIndex, rec.ERPTicketID))
			if err := txn.Set(reverseKey, []byte(strconv.Itoa(rec.ChatwootID))); err != nil {
				return err
			}
		}
		return nil
	})
}

// GetTicketByERPTicketID recupera o registro local a partir do ID do atendimento no ERP.
func (s *Store) GetTicketByERPTicketID(erpTicketID int) (*TicketRecord, error) {
	if erpTicketID <= 0 {
		return nil, nil
	}

	reverseKey := []byte(fmt.Sprintf("%s%d", prefixERPIndex, erpTicketID))
	var chatwootID int
	err := s.db.View(func(txn *badger.Txn) error {
		id, err := readIntValue(txn, reverseKey, func(val []byte) (int, error) {
			return strconv.Atoi(strings.TrimSpace(string(val)))
		})
		if err != nil {
			return err
		}
		chatwootID = id
		return nil
	})
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if chatwootID <= 0 {
		return nil, nil
	}

	rec, err := s.GetTicket(chatwootID)
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.ERPTicketID != erpTicketID {
		return nil, nil
	}
	return rec, nil
}

// DeleteTicketMapping remove o registro local e os índices Chatwoot <-> ERP de um chamado.
func (s *Store) DeleteTicketMapping(chatwootID int) error {
	if chatwootID <= 0 {
		return nil
	}

	key := []byte(fmt.Sprintf("%s%d", prefixTicket, chatwootID))
	idxKey := []byte(fmt.Sprintf("%s%d", prefixChatwoot, chatwootID))

	return s.db.Update(func(txn *badger.Txn) error {
		erpTicketID, err := readIntValue(txn, idxKey, func(val []byte) (int, error) {
			return strconv.Atoi(strings.TrimSpace(string(val)))
		})
		if err != nil {
			return err
		}

		for _, target := range [][]byte{key, idxKey} {
			if err := txn.Delete(target); err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
				return err
			}
		}
		if erpTicketID > 0 {
			reverseKey := []byte(fmt.Sprintf("%s%d", prefixERPIndex, erpTicketID))
			if err := txn.Delete(reverseKey); err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
				return err
			}
		}
		return nil
	})
}

// readIntValue lê uma chave e converte o valor em inteiro usando o parser informado.
// Retorna 0 sem erro quando a chave não existe.
func readIntValue(txn *badger.Txn, key []byte, parse func([]byte) (int, error)) (int, error) {
	item, err := txn.Get(key)
	if errors.Is(err, badger.ErrKeyNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	var parsed int
	err = item.Value(func(val []byte) error {
		n, parseErr := parse(val)
		if parseErr != nil {
			return parseErr
		}
		parsed = n
		return nil
	})
	if err != nil {
		return 0, err
	}
	return parsed, nil
}

// ListTicketsByPeriod retorna todos os chamados salvos cuja sincronização ou entrada caia no período (para a API do Kanban).
func (s *Store) ListTicketsByPeriod(start, end time.Time) ([]TicketRecord, error) {
	var results []TicketRecord
	prefix := []byte(prefixTicket)

	err := s.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.Prefix = prefix
		it := txn.NewIterator(opts)
		defer it.Close()

		for it.Rewind(); it.Valid(); it.Next() {
			err := it.Item().Value(func(val []byte) error {
				var rec TicketRecord
				if err := json.Unmarshal(val, &rec); err != nil {
					return err
				}
				if len(rec.SLATimeline) > 0 {
					entered := rec.SLATimeline[0].EnteredAt
					if (entered.Equal(start) || entered.After(start)) && (entered.Equal(end) || entered.Before(end)) {
						results = append(results, rec)
					}
				} else if (rec.SyncedAt.Equal(start) || rec.SyncedAt.After(start)) && (rec.SyncedAt.Equal(end) || rec.SyncedAt.Before(end)) {
					results = append(results, rec)
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		return nil
	})

	return results, err
}
