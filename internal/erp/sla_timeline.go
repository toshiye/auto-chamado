package erp

import (
	"math"
	"strings"
	"time"

	"autochamados/internal/config"
	"autochamados/internal/storage"
)

// slaTimelineLayout é o formato local (sem offset) usado em inicioEm/fimEm,
// alinhado aos demais campos de data/hora do ERP.
const slaTimelineLayout = "2006-01-02T15:04:05"

// SLATimelineEntry representa uma passagem de atendimento no payload do ERP:
// início (primeira resposta humana ou entrada no departamento), fim (saída ou
// última atividade) e duração em horas.
type SLATimelineEntry struct {
	UsuarioID   int     `json:"usuarioId"`
	UsuarioNome string  `json:"usuarioNome"`
	InicioEm    string  `json:"inicioEm"`
	FimEm       string  `json:"fimEm"`
	Horas       float64 `json:"horas"`
}

// BuildSLATimeline converte a timeline por departamento (persistida em
// TicketRecord.SLATimeline) no formato slaTimeline do payload do ERP.
func BuildSLATimeline(entries []storage.DepartmentSLA) []SLATimelineEntry {
	out := make([]SLATimelineEntry, 0, len(entries))
	for _, entry := range entries {
		mapped, ok := buildSLATimelineEntry(entry)
		if !ok {
			continue
		}
		out = append(out, mapped)
	}
	return out
}

func buildSLATimelineEntry(entry storage.DepartmentSLA) (SLATimelineEntry, bool) {
	inicio, ok := slaEntryStart(entry)
	if !ok {
		return SLATimelineEntry{}, false
	}
	fim := slaEntryEnd(entry, inicio)

	usuarioID := entry.AgentID
	if usuarioID < 0 {
		usuarioID = 0
	}
	usuarioNome := strings.TrimSpace(entry.AgentName)
	if usuarioNome == "" {
		// agent_id == 0 / transferência sem resposta / atendente sem time:
		// usa o departamento como identificação da passagem.
		usuarioNome = strings.TrimSpace(entry.Department)
	}

	return SLATimelineEntry{
		UsuarioID:   usuarioID,
		UsuarioNome: usuarioNome,
		InicioEm:    inicio.In(config.BrLocation).Format(slaTimelineLayout),
		FimEm:       fim.In(config.BrLocation).Format(slaTimelineLayout),
		Horas:       roundHours(fim.Sub(inicio)),
	}, true
}

// slaEntryStart define o marco inicial da passagem: transferência sem resposta
// começa na entrada do departamento; com resposta humana, começa na primeira
// resposta; sem nenhum dos dois, recai para a entrada.
func slaEntryStart(entry storage.DepartmentSLA) (time.Time, bool) {
	if entry.TransferredNoReply {
		if !entry.EnteredAt.IsZero() {
			return entry.EnteredAt.In(config.BrLocation), true
		}
		return time.Time{}, false
	}
	if entry.FirstResponseAt != nil && !entry.FirstResponseAt.IsZero() {
		return entry.FirstResponseAt.In(config.BrLocation), true
	}
	if !entry.EnteredAt.IsZero() {
		return entry.EnteredAt.In(config.BrLocation), true
	}
	return time.Time{}, false
}

// slaEntryEnd define o marco final: saída explícita do departamento ou, para o
// segmento ainda aberto, EnteredAt + RetentionSecs (que equivale ao último
// instante de atividade usado pelo motor de SLA).
func slaEntryEnd(entry storage.DepartmentSLA, inicio time.Time) time.Time {
	if entry.ExitedAt != nil && !entry.ExitedAt.IsZero() {
		return clampTimelineEnd(entry.ExitedAt.In(config.BrLocation), inicio)
	}
	if entry.RetentionSecs > 0 && !entry.EnteredAt.IsZero() {
		end := entry.EnteredAt.In(config.BrLocation).Add(time.Duration(entry.RetentionSecs) * time.Second)
		return clampTimelineEnd(end, inicio)
	}
	return inicio
}

func clampTimelineEnd(end, start time.Time) time.Time {
	if end.Before(start) {
		return start
	}
	return end
}

func roundHours(d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	hours := d.Seconds() / 3600
	return math.Round(hours*100) / 100
}

// cleanSLATimeline normaliza a timeline e garante JSON [] (nunca null).
func cleanSLATimeline(entries []SLATimelineEntry) []SLATimelineEntry {
	out := make([]SLATimelineEntry, 0, len(entries))
	for _, entry := range entries {
		id := entry.UsuarioID
		if id < 0 {
			id = 0
		}
		horas := entry.Horas
		if horas < 0 || math.IsNaN(horas) || math.IsInf(horas, 0) {
			horas = 0
		}
		out = append(out, SLATimelineEntry{
			UsuarioID:   id,
			UsuarioNome: strings.TrimSpace(entry.UsuarioNome),
			InicioEm:    strings.TrimSpace(entry.InicioEm),
			FimEm:       strings.TrimSpace(entry.FimEm),
			Horas:       math.Round(horas*100) / 100,
		})
	}
	return out
}

// sameSLATimeline compara duas timelines item a item, tolerando espaços e
// instantes equivalentes em formatos distintos (local vs. RFC3339).
func sameSLATimeline(a, b []SLATimelineEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].UsuarioID != b[i].UsuarioID ||
			strings.TrimSpace(a[i].UsuarioNome) != strings.TrimSpace(b[i].UsuarioNome) ||
			!sameTimelineInstant(a[i].InicioEm, b[i].InicioEm) ||
			!sameTimelineInstant(a[i].FimEm, b[i].FimEm) ||
			math.Abs(a[i].Horas-b[i].Horas) > 0.0001 {
			return false
		}
	}
	return true
}

func sameTimelineInstant(a, b string) bool {
	left := strings.TrimSpace(a)
	right := strings.TrimSpace(b)
	if left == right {
		return true
	}
	if ta, errA := time.Parse(time.RFC3339, left); errA == nil {
		if tb, errB := time.Parse(time.RFC3339, right); errB == nil {
			return ta.Equal(tb)
		}
	}
	ta, errA := time.ParseInLocation(slaTimelineLayout, left, config.BrLocation)
	tb, errB := time.ParseInLocation(slaTimelineLayout, right, config.BrLocation)
	if errA == nil && errB == nil {
		return ta.Equal(tb)
	}
	return false
}
