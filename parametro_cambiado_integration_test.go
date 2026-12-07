package catalogos_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	catclient "github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/catalogos"
	eventosv1 "github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/eventos/ai27/eventos/v1"
	catalogos "github.com/AI27-Tech/pf-svc-catalogos"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/dbtest"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/parametros"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"
)

// Pruebas del tiempo de alerta de pérdida de señal y del evento
// parametro.cambiado (E2-T14, DEC-166, tracer.55).

const rutaAlerta = "/api/v1/parametros/alerta-sin-senal"

type evParametro struct {
	AgregadoID, Sensibilidad string
	Version                  int
	OcurridoEn               time.Time
	Msg                      *eventosv1.ParametroCambiado
}

// eventosParametro lee la outbox decodificando cada payload contra el mensaje
// ParametroCambiado del contrato (protojson estricto).
func eventosParametro(t *testing.T, ctx context.Context, admin *pgx.Conn) []evParametro {
	t.Helper()
	rows, err := admin.Query(ctx, `
		SELECT agregado_id, version, sensibilidad, ocurrido_en, payload::text
		  FROM catalogos.outbox WHERE tipo = 'parametro.cambiado' ORDER BY id`)
	if err != nil {
		t.Fatalf("leer outbox: %v", err)
	}
	defer rows.Close()
	var out []evParametro
	for rows.Next() {
		var e evParametro
		var payload string
		if err := rows.Scan(&e.AgregadoID, &e.Version, &e.Sensibilidad, &e.OcurridoEn, &payload); err != nil {
			t.Fatalf("scan outbox: %v", err)
		}
		e.Msg = &eventosv1.ParametroCambiado{}
		if err := protojson.Unmarshal([]byte(payload), e.Msg); err != nil {
			t.Fatalf("payload %s no es un ParametroCambiado: %v", payload, err)
		}
		out = append(out, e)
	}
	return out
}

func TestUmbralAlertaSinSenal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m := moduloConCatalogos(t, ctx)
	admin, closeAdmin := dbtest.AdminConn(t, ctx)
	defer closeAdmin()
	mux := http.NewServeMux()
	m.Routes(mux)
	leer := func() catclient.UmbralAlertaSinSenal {
		t.Helper()
		status, cuerpo := pedir(t, mux, http.MethodGet, rutaAlerta, "")
		var u catclient.UmbralAlertaSinSenal
		if err := json.Unmarshal([]byte(cuerpo), &u); err != nil || status != http.StatusOK {
			t.Fatalf("GET: %d %s %v", status, cuerpo, err)
		}
		return u
	}

	// Semilla de 60 s, sin evento.
	if u := leer(); u.UmbralSegundos != 60 || u.ActualizadoEn == nil {
		t.Fatalf("GET inicial = %+v; quiere 60 con actualizado_en", u)
	}
	if n := len(eventosParametro(t, ctx, admin)); n != 0 {
		t.Fatalf("la semilla no emite evento; hay %d", n)
	}

	// Inválidos: 400 y nada cambia.
	for _, c := range []string{`{"umbral_segundos":0}`, `{"umbral_segundos":-1}`, `{}`, `{"umbral_segundos":1.5}`, `{"umbral_segundos":2147483648}`, `{"umbral_segundos":"9"}`, `no json`} {
		if status, cuerpo := pedir(t, mux, http.MethodPut, rutaAlerta, c); status != http.StatusBadRequest {
			t.Errorf("PUT %s: %d %s; quiere 400", c, status, cuerpo)
		}
	}
	if n := len(eventosParametro(t, ctx, admin)); n != 0 || leer().UmbralSegundos != 60 {
		t.Fatalf("los PUT inválidos no cambian nada ni emiten evento (%d eventos)", n)
	}

	// Cada PUT válido (también el máximo int32) publica, con cambiado_en
	// estrictamente creciente y igual al actualizado_en que se lee.
	valores := []int{90, 90, 1, 2147483647, 45}
	for _, v := range valores {
		body, _ := json.Marshal(catclient.UmbralAlertaSinSenalEntrada{UmbralSegundos: v})
		if status, cuerpo := pedir(t, mux, http.MethodPut, rutaAlerta, string(body)); status != http.StatusOK {
			t.Fatalf("PUT %d: %d %s", v, status, cuerpo)
		}
	}
	evs := eventosParametro(t, ctx, admin)
	if len(evs) != len(valores) {
		t.Fatalf("%d eventos; quiere %d", len(evs), len(valores))
	}
	var previo time.Time
	for i, e := range evs {
		if e.AgregadoID != "alerta_sin_senal" || e.Msg.Nombre != "alerta_sin_senal" || e.Version != 1 ||
			e.Sensibilidad != "amplia" || int(e.Msg.ValorSegundos) != valores[i] {
			t.Errorf("evento %d = %+v %+v; quiere alerta_sin_senal con %d", i, e, e.Msg, valores[i])
		}
		if en := e.Msg.CambiadoEn.AsTime(); !en.After(previo) {
			t.Errorf("cambiado_en %v no es posterior a %v", en, previo)
		} else {
			previo = en
		}
	}
	if u := leer(); !u.ActualizadoEn.Equal(previo) || u.UmbralSegundos != 45 {
		t.Fatalf("GET = %+v; quiere 45 con actualizado_en = último cambiado_en %v", u, previo)
	}

	// El reloj no puede hacer retroceder cambiado_en: con actualizado_en en el
	// futuro, el PUT toma el último + 1 µs.
	futuro := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	dbtest.Exec(t, ctx, admin, `UPDATE catalogos.umbral_alerta_sin_senal SET actualizado_en = '`+futuro.Format(time.RFC3339Nano)+`'`)
	if status, cuerpo := pedir(t, mux, http.MethodPut, rutaAlerta, `{"umbral_segundos":50}`); status != http.StatusOK {
		t.Fatalf("PUT con reloj atrasado: %d %s", status, cuerpo)
	}
	if u := leer(); !u.ActualizadoEn.Equal(futuro.Add(time.Microsecond)) {
		t.Fatalf("actualizado_en = %v; quiere %v", u.ActualizadoEn, futuro.Add(time.Microsecond))
	}

	// Fachada en proceso (I3).
	if _, err := m.Comandos().FijarUmbralAlertaSinSenal(ctx, catclient.UmbralAlertaSinSenalEntrada{UmbralSegundos: 0}); err == nil {
		t.Fatal("fachada Fijar(0) debe fallar con validación")
	}
	if u, err := m.Consultas().ObtenerUmbralAlertaSinSenal(ctx); err != nil || u.UmbralSegundos != 50 {
		t.Fatalf("fachada Obtener: %+v %v; quiere 50", u, err)
	}
}

// TestUmbralFrescuraPublicaParametroCambiado: el PUT de frescura publica además
// parametro.cambiado con nombre frescura_posicion.
func TestUmbralFrescuraPublicaParametroCambiado(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m := moduloConCatalogos(t, ctx)
	admin, closeAdmin := dbtest.AdminConn(t, ctx)
	defer closeAdmin()
	mux := http.NewServeMux()
	m.Routes(mux)
	for _, v := range []string{`{"umbral_segundos":400}`, `{"umbral_segundos":2147483648}`, `{"umbral_segundos":500}`} {
		pedir(t, mux, http.MethodPut, rutaUmbral, v)
	}
	evs := eventosParametro(t, ctx, admin)
	if len(evs) != 2 || evs[0].AgregadoID != "frescura_posicion" || evs[0].Msg.ValorSegundos != 400 ||
		evs[1].Msg.ValorSegundos != 500 || !evs[1].Msg.CambiadoEn.AsTime().After(evs[0].Msg.CambiadoEn.AsTime()) {
		t.Fatalf("eventos = %+v; quiere dos de frescura_posicion (400, 500) crecientes", evs)
	}
}

// TestParametrosRepublicacion: al arrancar se republica el valor vigente de los
// parámetros que alguien fijó, con su cambiado_en ORIGINAL; el que nunca se fijó
// no se republica y repetirla no apila avisos.
func TestParametrosRepublicacion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m := moduloConDeps(t, ctx, catalogos.Deps{BusPublisher: &publicadorRegistro{}})
	admin, closeAdmin := dbtest.AdminConn(t, ctx)
	defer closeAdmin()
	mux := http.NewServeMux()
	m.Routes(mux)

	// Solo frescura se fija; alerta queda en su semilla.
	pedir(t, mux, http.MethodPut, rutaUmbral, `{"umbral_segundos":420}`)
	var original time.Time
	if err := admin.QueryRow(ctx, `SELECT actualizado_en FROM catalogos.umbral_frescura`).Scan(&original); err != nil {
		t.Fatalf("leer actualizado_en: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	dbtest.Exec(t, ctx, admin, `UPDATE catalogos.outbox SET publicado = true`) // el aviso orgánico ya salió

	rep := m.Workers()[2]
	if err := rep.Ready(ctx); err == nil {
		t.Fatal("antes de Run, Ready debe fallar")
	}
	runCtx, stop := context.WithCancel(ctx)
	hecho := make(chan error, 1)
	go func() { hecho <- rep.Run(runCtx) }()
	for rep.Ready(ctx) != nil && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	evs := eventosParametro(t, ctx, admin)
	if len(evs) != 2 {
		t.Fatalf("%d eventos; quiere el orgánico y una republicación", len(evs))
	}
	r := evs[1]
	if r.AgregadoID != "frescura_posicion" || r.Msg.ValorSegundos != 420 || !r.Msg.CambiadoEn.AsTime().Equal(original) {
		t.Errorf("republicación = %+v; quiere frescura_posicion 420 con cambiado_en original %v", r.Msg, original)
	}
	if !r.OcurridoEn.After(original.Add(10 * time.Millisecond)) {
		t.Errorf("ocurrido_en = %v; el hecho de republicar ocurre ahora, no en %v", r.OcurridoEn, original)
	}

	// Repetir con el aviso pendiente no apila; ya drenado, republica el mismo par.
	repo := parametros.NewRepositorio(poolDePrueba(t, ctx))
	if n, err := repo.Republicar(ctx); err != nil || n != 0 {
		t.Fatalf("republicar con aviso pendiente: %d %v; quiere 0", n, err)
	}
	dbtest.Exec(t, ctx, admin, `UPDATE catalogos.outbox SET publicado = true`)
	if n, err := repo.Republicar(ctx); err != nil || n != 1 {
		t.Fatalf("republicar con la outbox drenada: %d %v; quiere 1", n, err)
	}
	if e := eventosParametro(t, ctx, admin); len(e) != 3 || !e[2].Msg.CambiadoEn.AsTime().Equal(original) {
		t.Fatalf("la segunda republicación debe llevar el mismo cambiado_en %v: %+v", original, e)
	}

	stop()
	if err := <-hecho; err != nil {
		t.Fatalf("Run: %v", err)
	}
}
