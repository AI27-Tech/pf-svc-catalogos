package enlaces

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

// claveBloqueoRepublicacion serializa dos arranques simultáneos (réplicas) que
// republican a la vez; es un número fijo propio de esta tarea.
const claveBloqueoRepublicacion = 0x656e6c6d // "enlm"

// Republicar vuelve a publicar `enlace_motive.cambiado` por cada vigencia
// ABIERTA (estado inicial de `procesamiento`, contrato tracer.53): causa
// `republicacion`, y `cambiado_en` = `vigente_desde` ORIGINAL, nunca now(), para
// que no pise un cambio real posterior. Las vigencias cerradas no se
// republican. Devuelve cuántos eventos escribió.
//
// Es seguro repetirla: el consumidor es idempotente por (enlace_id,
// cambiado_en), y aquí no se apila el mismo aviso mientras el anterior siga
// pendiente en la outbox (un reinicio en bucle no la llena). Una vigencia que
// se cerró después ya no sale: el consumidor tampoco la reabre si le llegara
// tarde (descarta la abierta de `cambiado_en` más viejo que la cerrada).
func (r *Repositorio) Republicar(ctx context.Context) (int, error) {
	n := 0
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, claveBloqueoRepublicacion); err != nil {
			return fmt.Errorf("bloqueo: %w", err)
		}
		rows, err := tx.Query(ctx, `
			SELECT `+columnas+` FROM catalogos.enlace_motive
			 WHERE vigente_hasta IS NULL ORDER BY enlace_id`)
		if err != nil {
			return fmt.Errorf("leer vigentes: %w", err)
		}
		abiertas, err := escanearFilas(rows)
		if err != nil {
			return err
		}
		ahora := time.Now().UTC()
		for _, e := range abiertas {
			var pendiente bool
			if err := tx.QueryRow(ctx, `
				SELECT EXISTS (SELECT 1 FROM catalogos.outbox
				                WHERE tipo = $1 AND agregado_id = $2 AND NOT publicado
				                  AND payload->>'causa' = $3 AND payload->>'cambiado_en' = $4)`,
				TipoEvento, e.Id.String(), CausaRepublicacion, marca(e.VigenteDesde)).Scan(&pendiente); err != nil {
				return fmt.Errorf("buscar pendiente: %w", err)
			}
			if pendiente {
				continue
			}
			if err := publicar(ctx, r.pub, tx, e, CausaRepublicacion, e.VigenteDesde, ahora); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("enlaces: republicar: %w", err)
	}
	return n, nil
}

// Republicador es el worker que dispara Republicar al arrancar. Cumple
// worker.Worker (ADR 29 §6): la raíz lo arranca junto al relay de la outbox. Lo
// reintenta con espera creciente hasta lograrlo y entonces queda en reposo hasta
// que se cancele el contexto. Ready falla hasta que la primera republicación
// termina: el servicio no se declara listo sin haber sembrado el estado inicial.
type Republicador struct {
	nombre     string
	republicar func(context.Context) (int, error)
	hecho      atomic.Bool
}

// NewRepublicador construye el worker sobre el repositorio.
func NewRepublicador(repo *Repositorio) *Republicador {
	return NewRepublicadorDe("republicar-enlaces:catalogos", repo.Republicar)
}

// NewRepublicadorDe da el mismo ciclo (reintento y Ready) a cualquier función
// de republicación, p. ej. la de parametro.cambiado.
func NewRepublicadorDe(nombre string, republicar func(context.Context) (int, error)) *Republicador {
	return &Republicador{nombre: nombre, republicar: republicar}
}

// Name es el nombre estable del worker (etiqueta de métricas y logs).
func (w *Republicador) Name() string { return w.nombre }

// Run republica el estado inicial y bloquea hasta que ctx se cancele.
func (w *Republicador) Run(ctx context.Context) error {
	espera := time.Second
	for !w.hecho.Load() {
		n, err := w.republicar(ctx)
		if err == nil {
			w.hecho.Store(true)
			slog.Info("estado inicial republicado", slog.String("worker", w.nombre), slog.Int("eventos", n))
			break
		}
		if ctx.Err() != nil {
			return nil
		}
		slog.Warn("republicación fallida; se reintenta", slog.String("worker", w.nombre), slog.Any("error", err), slog.Duration("espera", espera))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(espera):
		}
		espera = min(espera*2, 30*time.Second)
	}
	<-ctx.Done()
	return nil
}

// Ready es nil una vez que la republicación inicial terminó.
func (w *Republicador) Ready(context.Context) error {
	if !w.hecho.Load() {
		return fmt.Errorf("%s: republicación inicial pendiente", w.nombre)
	}
	return nil
}
