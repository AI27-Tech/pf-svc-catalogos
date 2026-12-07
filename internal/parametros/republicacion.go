package parametros

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// claveBloqueoRepublicacion serializa dos arranques simultáneos (réplicas).
const claveBloqueoRepublicacion = 0x70617261 // "para"

// Republicar vuelve a publicar parametro.cambiado con el valor vigente de cada
// parámetro que alguien fijó alguna vez (version > 1), con su `cambiado_en`
// ORIGINAL (nunca now()) para que no pise un cambio real posterior. Un
// parámetro sin fijar no se republica: rige el valor inicial del consumidor.
// Devuelve cuántos eventos escribió.
//
// Es repetible: el consumidor es idempotente por (nombre, cambiado_en) y no se
// apila el mismo aviso mientras siga pendiente en la outbox.
// shortcut: version > 1 como "fijado alguna vez" no cubre una fila borrada a
// mano y reinsertada por el upsert; subir a una columna `fijado` si ocurre.
func (r *Repositorio) Republicar(ctx context.Context) (int, error) {
	n := 0
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, claveBloqueoRepublicacion); err != nil {
			return fmt.Errorf("bloqueo: %w", err)
		}
		ahora := time.Now().UTC()
		for _, p := range []parametro{frescura, alerta} {
			var s int
			var en time.Time
			err := tx.QueryRow(ctx, `SELECT umbral_segundos, actualizado_en FROM `+p.tabla+` WHERE version > 1`).Scan(&s, &en)
			if err == pgx.ErrNoRows {
				continue
			}
			if err != nil {
				return fmt.Errorf("leer %s: %w", p.nombre, err)
			}
			var pendiente bool
			if err := tx.QueryRow(ctx, `
				SELECT EXISTS (SELECT 1 FROM catalogos.outbox
				                WHERE tipo = $1 AND agregado_id = $2 AND NOT publicado
				                  AND (payload->>'cambiado_en')::timestamptz = $3)`,
				TipoParametroCambio, p.nombre, en).Scan(&pendiente); err != nil {
				return fmt.Errorf("buscar pendiente: %w", err)
			}
			if pendiente {
				continue
			}
			if err := r.publicarCambio(ctx, tx, p, s, en, ahora); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("parametros: republicar: %w", err)
	}
	return n, nil
}
