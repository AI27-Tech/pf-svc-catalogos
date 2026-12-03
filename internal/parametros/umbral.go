package parametros

import (
	"context"
	"errors"
	"fmt"

	catclient "github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/catalogos"
	"github.com/AI27-Tech/pf-pkg-platform-go/outbox"
	"github.com/AI27-Tech/pf-svc-catalogos/internal"
	"github.com/jackc/pgx/v5"
)

// EntidadParametro y IDFrescuraPosicion identifican el parámetro en el evento
// catalogo.actualizado (contrato tracer.52).
const (
	EntidadParametro   = "parametro"
	IDFrescuraPosicion = "frescura-posicion"
)

// maxUmbralSegundos es el máximo de la columna INTEGER (límite de tipo, no regla
// de negocio): más allá Postgres respondería "integer out of range" como 500.
const maxUmbralSegundos = 2147483647

// ErrUmbralInvalido indica un umbral que no es un entero entre 1 y 2147483647.
var ErrUmbralInvalido = errors.New("parametros: umbral_segundos debe ser un entero entre 1 y 2147483647")

// Comandos es lo que el repositorio necesita del pool: leer y abrir
// transacciones, porque fijar el umbral y publicar el evento se comprometen
// juntos (P17). La implementa *pgxpool.Pool.
type Comandos interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Repositorio lee y escribe el umbral de frescura.
type Repositorio struct {
	db  Comandos
	pub *outbox.Publisher
}

// NewRepositorio construye el repositorio sobre el pool de svc_catalogos.
func NewRepositorio(db Comandos) *Repositorio {
	return &Repositorio{db: db, pub: outbox.NewPublisher()}
}

// Obtener devuelve el umbral vigente (300 s si nadie lo ha fijado: la
// migración 0013 lo siembra).
func (r *Repositorio) Obtener(ctx context.Context) (catclient.UmbralFrescura, error) {
	var u catclient.UmbralFrescura
	var en = new(catclient.MarcaTiempo)
	err := r.db.QueryRow(ctx,
		`SELECT umbral_segundos, actualizado_en FROM catalogos.umbral_frescura`).
		Scan(&u.UmbralSegundos, en)
	if err != nil {
		return catclient.UmbralFrescura{}, fmt.Errorf("parametros: obtener umbral: %w", err)
	}
	u.ActualizadoEn = en
	return u, nil
}

// Fijar reemplaza el umbral y emite catalogo.actualizado en la MISMA
// transacción (P17). ErrUmbralInvalido si segundos está fuera de 1..2147483647. El upsert cubre la
// fila ausente por si alguien la borró a mano; la migración la siembra.
func (r *Repositorio) Fijar(ctx context.Context, e catclient.UmbralFrescuraEntrada) (catclient.UmbralFrescura, error) {
	if e.UmbralSegundos < 1 || e.UmbralSegundos > maxUmbralSegundos {
		return catclient.UmbralFrescura{}, ErrUmbralInvalido
	}
	var u catclient.UmbralFrescura
	en := new(catclient.MarcaTiempo)
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		var version int
		err := tx.QueryRow(ctx, `
			INSERT INTO catalogos.umbral_frescura (id, umbral_segundos)
			VALUES (true, $1)
			ON CONFLICT (id) DO UPDATE
			   SET umbral_segundos = EXCLUDED.umbral_segundos,
			       version = catalogos.umbral_frescura.version + 1,
			       actualizado_en = now()
			RETURNING umbral_segundos, version, actualizado_en`, e.UmbralSegundos).
			Scan(&u.UmbralSegundos, &version, en)
		if err != nil {
			return fmt.Errorf("guardar umbral: %w", err)
		}
		return internal.PublicarActualizacion(ctx, r.pub, tx, internal.EntidadActualizada{
			Entidad: EntidadParametro, EntidadID: IDFrescuraPosicion, Version: version,
		})
	})
	if err != nil {
		return catclient.UmbralFrescura{}, fmt.Errorf("parametros: fijar umbral: %w", err)
	}
	u.ActualizadoEn = en
	return u, nil
}
