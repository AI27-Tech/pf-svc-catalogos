package parametros

import (
	"context"
	"errors"
	"fmt"
	"time"

	catclient "github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/catalogos"
	"github.com/AI27-Tech/pf-pkg-platform-go/outbox"
	"github.com/AI27-Tech/pf-svc-catalogos/internal"
	"github.com/jackc/pgx/v5"
)

// EntidadParametro y los IDs identifican cada parámetro en catalogo.actualizado.
const (
	EntidadParametro    = "parametro"
	IDFrescuraPosicion  = "frescura-posicion"
	IDAlertaSinSenal    = "alerta-sin-senal"
	TipoParametroCambio = "parametro.cambiado" // tracer.55; agregado = nombre
)

// parametro describe un parámetro de valor único. tabla y nombre son constantes
// del código (nunca entrada externa): por eso se concatenan en el SQL.
type parametro struct{ tabla, nombre, id string }

var (
	frescura = parametro{"catalogos.umbral_frescura", "frescura_posicion", IDFrescuraPosicion}
	alerta   = parametro{"catalogos.umbral_alerta_sin_senal", "alerta_sin_senal", IDAlertaSinSenal}
)

// maxUmbralSegundos es el máximo de la columna INTEGER y del int32 de
// parametro.cambiado (límite de tipo, no regla de negocio): más allá Postgres
// respondería "integer out of range" como 500.
const maxUmbralSegundos = 2147483647

// ErrUmbralInvalido indica un umbral que no es un entero entre 1 y 2147483647.
var ErrUmbralInvalido = errors.New("parametros: umbral_segundos debe ser un entero entre 1 y 2147483647")

// Comandos es lo que el repositorio necesita del pool: leer y abrir
// transacciones, porque fijar el umbral y publicar sus eventos se comprometen
// juntos (P17). La implementa *pgxpool.Pool.
type Comandos interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Repositorio lee y escribe los umbrales (frescura de la posición y alerta de
// pérdida de señal).
type Repositorio struct {
	db  Comandos
	pub *outbox.Publisher
}

// NewRepositorio construye el repositorio sobre el pool de svc_catalogos.
func NewRepositorio(db Comandos) *Repositorio {
	return &Repositorio{db: db, pub: outbox.NewPublisher()}
}

// Obtener devuelve el umbral de frescura vigente (300 s si nadie lo ha fijado:
// la migración 0013 lo siembra).
func (r *Repositorio) Obtener(ctx context.Context) (catclient.UmbralFrescura, error) {
	s, en, err := r.leer(ctx, frescura)
	return catclient.UmbralFrescura{UmbralSegundos: s, ActualizadoEn: &en}, err
}

// ObtenerAlerta devuelve el tiempo de alerta vigente (90 s si nadie lo ha
// fijado: 0017 lo siembra en 60 y 0019 lo sube a 90).
func (r *Repositorio) ObtenerAlerta(ctx context.Context) (catclient.UmbralAlertaSinSenal, error) {
	s, en, err := r.leer(ctx, alerta)
	return catclient.UmbralAlertaSinSenal{UmbralSegundos: s, ActualizadoEn: &en}, err
}

// Fijar reemplaza el umbral de frescura; ver fijar.
func (r *Repositorio) Fijar(ctx context.Context, e catclient.UmbralFrescuraEntrada) (catclient.UmbralFrescura, error) {
	s, en, err := r.fijar(ctx, frescura, e.UmbralSegundos)
	if err != nil {
		return catclient.UmbralFrescura{}, err
	}
	return catclient.UmbralFrescura{UmbralSegundos: s, ActualizadoEn: &en}, nil
}

// FijarAlerta reemplaza el tiempo de alerta; ver fijar.
func (r *Repositorio) FijarAlerta(ctx context.Context, e catclient.UmbralAlertaSinSenalEntrada) (catclient.UmbralAlertaSinSenal, error) {
	s, en, err := r.fijar(ctx, alerta, e.UmbralSegundos)
	if err != nil {
		return catclient.UmbralAlertaSinSenal{}, err
	}
	return catclient.UmbralAlertaSinSenal{UmbralSegundos: s, ActualizadoEn: &en}, nil
}

func (r *Repositorio) leer(ctx context.Context, p parametro) (int, time.Time, error) {
	var s int
	var en time.Time
	err := r.db.QueryRow(ctx, `SELECT umbral_segundos, actualizado_en FROM `+p.tabla).Scan(&s, &en)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("parametros: obtener %s: %w", p.nombre, err)
	}
	return s, en, nil
}

// fijar reemplaza el valor y emite catalogo.actualizado y parametro.cambiado en
// la MISMA transacción (P17). ErrUmbralInvalido si segundos está fuera de
// 1..2147483647. El upsert cubre la fila ausente por si alguien la borró a mano.
//
// `actualizado_en` es estrictamente creciente (si el reloj no supera al anterior
// toma el anterior + 1 µs) y es el mismo `cambiado_en` del evento: dos cambios
// del mismo nombre nunca empatan y la republicación lleva el instante original.
func (r *Repositorio) fijar(ctx context.Context, p parametro, segundos int) (int, time.Time, error) {
	if segundos < 1 || segundos > maxUmbralSegundos {
		return 0, time.Time{}, ErrUmbralInvalido
	}
	var s, version int
	var en time.Time
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO `+p.tabla+` (id, umbral_segundos)
			VALUES (true, $1)
			ON CONFLICT (id) DO UPDATE
			   SET umbral_segundos = EXCLUDED.umbral_segundos,
			       version = `+p.tabla+`.version + 1,
			       actualizado_en = greatest(now(), `+p.tabla+`.actualizado_en + interval '1 microsecond')
			RETURNING umbral_segundos, version, actualizado_en`, segundos).
			Scan(&s, &version, &en)
		if err != nil {
			return fmt.Errorf("guardar umbral: %w", err)
		}
		if err := internal.PublicarActualizacion(ctx, r.pub, tx, internal.EntidadActualizada{
			Entidad: EntidadParametro, EntidadID: p.id, Version: version,
		}); err != nil {
			return err
		}
		return r.publicarCambio(ctx, tx, p, s, en, time.Now().UTC())
	})
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("parametros: fijar %s: %w", p.nombre, err)
	}
	return s, en.UTC(), nil
}

// publicarCambio escribe parametro.cambiado con el valor completo. cambiadoEn
// es el instante del cambio; ocurridoEn, el de publicar (difieren al republicar).
func (r *Repositorio) publicarCambio(ctx context.Context, tx pgx.Tx, p parametro, segundos int, cambiadoEn, ocurridoEn time.Time) error {
	return r.pub.Publish(ctx, tx, outbox.Event{
		Tipo:         TipoParametroCambio,
		Version:      1,
		AgregadoID:   p.nombre, // clave de orden = nombre
		Sensibilidad: outbox.SensibilidadAmplia,
		OcurridoEn:   ocurridoEn,
		Payload: map[string]any{
			"nombre":         p.nombre,
			"valor_segundos": segundos,
			"cambiado_en":    cambiadoEn.UTC().Format(time.RFC3339Nano),
		},
	})
}
