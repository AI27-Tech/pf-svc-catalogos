package enlaces

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestValidarVehicleID(t *testing.T) {
	validos := []string{"1", "abc", "12345678", "a-b_c.d", "ñandú", "𝒳"}
	for _, s := range validos {
		if err := ValidarVehicleID(s); err != nil {
			t.Errorf("%q: %v; quiere válido", s, err)
		}
	}
	invalidos := map[string]string{
		"vacío": "", "espacio": " ", "interno": "a b", "tab": "a\tb", "salto": "a\nb",
		"NBSP": "a\u00a0b", "NBSP solo": "\u00a0", "em space": "\u2003", "ideográfico": "a\u3000b",
		"NEL": "\u0085", "BOM": "\ufeffx", "NUL": "a\x00b", "UTF-8 inválido": "a\xffb",
		"separador de línea": "a\u2028b",
	}
	for nombre, s := range invalidos {
		if err := ValidarVehicleID(s); !errors.Is(err, ErrVehicleIDInvalido) {
			t.Errorf("%s (%q): %v; quiere ErrVehicleIDInvalido", nombre, s, err)
		}
	}
}

// El intervalo [desde, hasta) nunca queda vacío ni invertido, aunque el reloj no
// avance o retroceda respecto de la apertura.
func TestInstanteDeCierre(t *testing.T) {
	desde := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	casos := []struct {
		nombre string
		ahora  time.Time
		quiere time.Time
	}{
		{"después", desde.Add(time.Hour), desde.Add(time.Hour)},
		{"igual", desde, desde.Add(time.Microsecond)},
		{"antes", desde.Add(-time.Hour), desde.Add(time.Microsecond)},
		{"trunca a µs", desde.Add(time.Second + 999*time.Nanosecond), desde.Add(time.Second)},
	}
	for _, c := range casos {
		if got := instanteDeCierre(c.ahora, desde); !got.Equal(c.quiere) {
			t.Errorf("%s: %v; quiere %v", c.nombre, got, c.quiere)
		}
	}
}

// El cursor solo acepta la forma canónica: uuid.Parse admite `urn:uuid:…`, llaves
// y sin guiones, que Postgres no castea igual (daba 500 en vez de 400). No toca
// la base: la validación va antes de la consulta.
func TestListarCursorNoCanonico(t *testing.T) {
	const u = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	for _, c := range []string{"urn:uuid:" + u, "{" + u + "}", strings.ReplaceAll(u, "-", ""), "basura", " " + u} {
		if _, err := (&Repositorio{}).Listar(context.Background(), &c, true); !errors.Is(err, ErrCursorInvalido) {
			t.Errorf("cursor %q: %v; quiere ErrCursorInvalido", c, err)
		}
	}
}

// falsaTx devuelve ErrNoRows `vacias` veces en QueryRow y luego un vehículo activo.
type falsaTx struct {
	pgx.Tx
	vacias, llamadas int
}

type filaFalsa struct{ err error }

func (f filaFalsa) Scan(dest ...any) error {
	if f.err == nil {
		*(dest[0].(*string)) = "activa"
	}
	return f.err
}

func (f *falsaTx) QueryRow(context.Context, string, ...any) pgx.Row {
	f.llamadas++
	if f.llamadas <= f.vacias {
		return filaFalsa{pgx.ErrNoRows}
	}
	return filaFalsa{}
}

// Dos versiones nuevas del vehículo durante la espera no dan un 404 falso; sin
// fila tras los intentos acotados sí es 404.
func TestBloquearVehiculoReintentoAcotado(t *testing.T) {
	tx := &falsaTx{vacias: intentosBloqueo - 1}
	if estado, err := bloquearVehiculo(context.Background(), tx, uuid.New()); err != nil || estado != "activa" {
		t.Fatalf("tras %d vacíos: %q %v; quiere activa", tx.vacias, estado, err)
	}
	tx = &falsaTx{vacias: 100}
	if _, err := bloquearVehiculo(context.Background(), tx, uuid.New()); !errors.Is(err, ErrVehiculoNoEncontrado) || tx.llamadas != intentosBloqueo {
		t.Fatalf("sin fila: %v tras %d intentos; quiere ErrVehiculoNoEncontrado tras %d", err, tx.llamadas, intentosBloqueo)
	}
}

// bdFalsa falla Begin con el error dado y cuenta los intentos.
type bdFalsa struct {
	Comandos
	err   error
	veces int
}

func (b *bdFalsa) Begin(context.Context) (pgx.Tx, error) { b.veces++; return nil, b.err }

// Un deadlock (40P01) se reintenta de forma acotada; cualquier otro error, no.
func TestEjecutarReintentaInterbloqueo(t *testing.T) {
	for _, c := range []struct {
		nombre string
		err    error
		veces  int
	}{
		{"deadlock", &pgconn.PgError{Code: "40P01"}, intentosTx},
		{"otro", &pgconn.PgError{Code: "23505"}, 1},
	} {
		bd := &bdFalsa{err: c.err}
		err := (&Repositorio{db: bd}).ejecutar(context.Background(), "x", uuid.New(), true, func(pgx.Tx) error { return nil })
		if err == nil || bd.veces != c.veces {
			t.Errorf("%s: %d intentos (%v); quiere %d y un error", c.nombre, bd.veces, err, c.veces)
		}
	}
}
