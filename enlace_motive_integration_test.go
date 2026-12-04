package catalogos_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	catclient "github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/catalogos"
	eventosv1 "github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/eventos/ai27/eventos/v1"
	platformerrors "github.com/AI27-Tech/pf-pkg-platform-go/errors"
	catalogos "github.com/AI27-Tech/pf-svc-catalogos"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/dbtest"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/enlaces"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/protobuf/encoding/protojson"
)

// Pruebas del enlace de vehículos de Motive (E2-T12, DEC-163, tracer.53): rutas
// y fachada contra Postgres real, con la precedencia de errores del contrato,
// los eventos de la outbox y la baja del vehículo.

// evEnlace es una fila de la outbox de tipo enlace_motive.cambiado, con su
// payload decodificado contra el mensaje EnlaceMotiveCambiado del contrato
// (protojson estricto: un campo que el .proto no tiene hace fallar la prueba).
type evEnlace struct {
	AgregadoID   string
	Version      int
	Sensibilidad string
	OcurridoEn   time.Time
	Msg          *eventosv1.EnlaceMotiveCambiado
	Crudo        map[string]any
}

func eventosEnlace(t *testing.T, ctx context.Context, admin *pgx.Conn) []evEnlace {
	t.Helper()
	rows, err := admin.Query(ctx, `
		SELECT agregado_id, version, sensibilidad, ocurrido_en, payload::text
		  FROM catalogos.outbox WHERE tipo = 'enlace_motive.cambiado' ORDER BY id`)
	if err != nil {
		t.Fatalf("leer outbox: %v", err)
	}
	defer rows.Close()
	var out []evEnlace
	for rows.Next() {
		var e evEnlace
		var payload string
		if err := rows.Scan(&e.AgregadoID, &e.Version, &e.Sensibilidad, &e.OcurridoEn, &payload); err != nil {
			t.Fatalf("scan outbox: %v", err)
		}
		e.Msg = &eventosv1.EnlaceMotiveCambiado{}
		if err := protojson.Unmarshal([]byte(payload), e.Msg); err != nil {
			t.Fatalf("payload %s no es un EnlaceMotiveCambiado: %v", payload, err)
		}
		if err := json.Unmarshal([]byte(payload), &e.Crudo); err != nil {
			t.Fatalf("payload: %v", err)
		}
		out = append(out, e)
	}
	return out
}

func decodificarEnlace(t *testing.T, cuerpo string) catclient.EnlaceMotive {
	t.Helper()
	var e catclient.EnlaceMotive
	if err := json.Unmarshal([]byte(cuerpo), &e); err != nil {
		t.Fatalf("decodificar enlace %q: %v", cuerpo, err)
	}
	return e
}

func decodificarEnlaceVehiculo(t *testing.T, cuerpo string) catclient.EnlaceMotiveVehiculo {
	t.Helper()
	var e catclient.EnlaceMotiveVehiculo
	if err := json.Unmarshal([]byte(cuerpo), &e); err != nil {
		t.Fatalf("decodificar enlace del vehículo %q: %v", cuerpo, err)
	}
	return e
}

func nuevoVehiculo(t *testing.T, ctx context.Context, m *catalogos.Module, economico string) uuid.UUID {
	t.Helper()
	v, err := m.Comandos().CrearVehiculo(ctx, catclient.VehiculoEntrada{
		Tipo: catclient.Coche, Estado: catclient.Activa, Economico: &economico,
	})
	if err != nil {
		t.Fatalf("CrearVehiculo: %v", err)
	}
	return v.Id
}

func rutaEnlace(id uuid.UUID) string { return "/api/v1/vehiculos/" + id.String() + "/enlace-motive" }

func cuerpoEnlace(vehicleID string) string {
	b, _ := json.Marshal(catclient.EnlaceMotiveEntrada{VehicleId: vehicleID})
	return string(b)
}

func pedirEnlaceMotive(t *testing.T, mux *http.ServeMux, ruta string) catclient.EnlaceMotiveVehiculo {
	t.Helper()
	status, cuerpo := pedir(t, mux, http.MethodGet, ruta, "")
	if status != http.StatusOK {
		t.Fatalf("GET %s: %d %s; quiere 200", ruta, status, cuerpo)
	}
	return decodificarEnlaceVehiculo(t, cuerpo)
}

// TestEnlaceMotiveCrearCambiarQuitar recorre el ciclo de vida por HTTP: alta,
// cambio (idempotente y no), quitar y la historia, con sus eventos.
func TestEnlaceMotiveCrearCambiarQuitar(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	m := moduloConCatalogos(t, ctx)
	admin, closeAdmin := dbtest.AdminConn(t, ctx)
	defer closeAdmin()
	mux := http.NewServeMux()
	m.Routes(mux)
	vid := nuevoVehiculo(t, ctx, m, "ECO-1")
	ruta := rutaEnlace(vid)

	// Sin enlace: 200 con vigente null e historia [] (no null).
	status, cuerpo := pedir(t, mux, http.MethodGet, ruta, "")
	var crudo map[string]json.RawMessage
	_ = json.Unmarshal([]byte(cuerpo), &crudo)
	if status != http.StatusOK || string(crudo["vigente"]) != "null" || string(crudo["historia"]) != "[]" {
		t.Fatalf("GET sin enlace: %d %s; quiere 200 con vigente null e historia []", status, cuerpo)
	}
	if e := eventosEnlace(t, ctx, admin); len(e) != 0 {
		t.Fatalf("leer no publica eventos; hay %d", len(e))
	}

	// POST: 201, vigencia abierta, evento `alta`.
	antes := time.Now().UTC().Add(-time.Second)
	status, cuerpo = pedir(t, mux, http.MethodPost, ruta, cuerpoEnlace("M-100"))
	if status != http.StatusCreated {
		t.Fatalf("POST: %d %s; quiere 201", status, cuerpo)
	}
	alta := decodificarEnlace(t, cuerpo)
	if alta.Fuente != "motive" || alta.VehicleId != "M-100" || alta.VehiculoId != vid ||
		alta.VigenteHasta != nil || alta.CausaCierre != nil || alta.VigenteDesde.Before(antes) {
		t.Fatalf("enlace creado = %+v", alta)
	}
	var crudoPost map[string]json.RawMessage
	_ = json.Unmarshal([]byte(cuerpo), &crudoPost)
	if string(crudoPost["vigente_hasta"]) != "null" || string(crudoPost["causa_cierre"]) != "null" {
		t.Fatalf("vigente_hasta y causa_cierre deben ir null en una vigencia abierta: %s", cuerpo)
	}
	evs := eventosEnlace(t, ctx, admin)
	if len(evs) != 1 {
		t.Fatalf("tras POST: %d eventos; quiere 1", len(evs))
	}
	e := evs[0]
	if e.AgregadoID != alta.Id.String() || e.Msg.EnlaceId != alta.Id.String() || e.Version != 1 || e.Sensibilidad != "amplia" ||
		e.Msg.Fuente != "motive" || e.Msg.VehicleId != "M-100" || e.Msg.VehiculoId != vid.String() || e.Msg.Causa != "alta" ||
		e.Msg.VigenteHasta != nil || !e.Msg.VigenteDesde.AsTime().Equal(alta.VigenteDesde) || !e.Msg.CambiadoEn.AsTime().Equal(alta.VigenteDesde) {
		t.Fatalf("evento de alta = %+v (crudo %v)", e.Msg, e.Crudo)
	}
	if _, hay := e.Crudo["vigente_hasta"]; hay {
		t.Fatalf("vigente_hasta debe omitirse mientras la vigencia está abierta: %v", e.Crudo)
	}

	// PUT con el mismo vehicle_id: 200, mismo enlace, sin vigencia ni evento nuevos.
	status, cuerpo = pedir(t, mux, http.MethodPut, ruta, cuerpoEnlace("M-100"))
	if status != http.StatusOK || decodificarEnlace(t, cuerpo).Id != alta.Id {
		t.Fatalf("PUT idempotente: %d %s; quiere 200 con el mismo enlace", status, cuerpo)
	}
	if n := len(eventosEnlace(t, ctx, admin)); n != 1 {
		t.Fatalf("PUT idempotente publicó eventos: %d; quiere 1 en total", n)
	}

	// PUT con otro vehicle_id: cierra y abre, dos eventos en ese orden.
	status, cuerpo = pedir(t, mux, http.MethodPut, ruta, cuerpoEnlace("M-200"))
	if status != http.StatusOK {
		t.Fatalf("PUT: %d %s; quiere 200", status, cuerpo)
	}
	nuevo := decodificarEnlace(t, cuerpo)
	if nuevo.Id == alta.Id || nuevo.VehicleId != "M-200" || nuevo.VigenteHasta != nil {
		t.Fatalf("enlace tras PUT = %+v", nuevo)
	}
	evs = eventosEnlace(t, ctx, admin)
	if len(evs) != 3 {
		t.Fatalf("tras PUT: %d eventos; quiere 3", len(evs))
	}
	cierre, apertura := evs[1], evs[2]
	if cierre.AgregadoID != alta.Id.String() || cierre.Msg.Causa != "cambio" || cierre.Msg.VehicleId != "M-100" || cierre.Msg.VigenteHasta == nil {
		t.Fatalf("evento de cierre = %+v", cierre.Msg)
	}
	if apertura.AgregadoID != nuevo.Id.String() || apertura.Msg.Causa != "cambio" || apertura.Msg.VehicleId != "M-200" || apertura.Msg.VigenteHasta != nil {
		t.Fatalf("evento de apertura = %+v", apertura.Msg)
	}
	// Sin hueco ni traslape: hasta del viejo == desde del nuevo, en BD, evento y respuesta.
	if !cierre.Msg.VigenteHasta.AsTime().Equal(nuevo.VigenteDesde) || !apertura.Msg.VigenteDesde.AsTime().Equal(nuevo.VigenteDesde) ||
		!cierre.Msg.CambiadoEn.AsTime().Equal(nuevo.VigenteDesde) || !apertura.Msg.CambiadoEn.AsTime().Equal(nuevo.VigenteDesde) {
		t.Fatalf("el cierre debe terminar donde empieza la apertura %v: cierre %+v apertura %+v", nuevo.VigenteDesde, cierre.Msg, apertura.Msg)
	}
	if !nuevo.VigenteDesde.After(alta.VigenteDesde) {
		t.Fatalf("la vigencia nueva (%v) debe ser posterior a la vieja (%v)", nuevo.VigenteDesde, alta.VigenteDesde)
	}

	// GET: vigente = nuevo; historia = [viejo cerrado por cambio].
	got := pedirEnlaceMotive(t, mux, ruta)
	if got.Vigente == nil || got.Vigente.Id != nuevo.Id || len(got.Historia) != 1 {
		t.Fatalf("GET tras PUT = %+v", got)
	}
	h := got.Historia[0]
	if h.Id != alta.Id || h.VigenteHasta == nil || !h.VigenteHasta.Equal(nuevo.VigenteDesde) || h.CausaCierre == nil || *h.CausaCierre != "cambio" {
		t.Fatalf("historia[0] = %+v", h)
	}

	// DELETE: 204, cierra sin borrar, evento `quitado`.
	if status, cuerpo = pedir(t, mux, http.MethodDelete, ruta, ""); status != http.StatusNoContent || cuerpo != "" {
		t.Fatalf("DELETE: %d %q; quiere 204 sin cuerpo", status, cuerpo)
	}
	evs = eventosEnlace(t, ctx, admin)
	if len(evs) != 4 || evs[3].AgregadoID != nuevo.Id.String() || evs[3].Msg.Causa != "quitado" || evs[3].Msg.VigenteHasta == nil ||
		!evs[3].Msg.CambiadoEn.AsTime().Equal(evs[3].Msg.VigenteHasta.AsTime()) {
		t.Fatalf("evento de quitar = %d eventos, último %+v", len(evs), evs[len(evs)-1].Msg)
	}
	got = pedirEnlaceMotive(t, mux, ruta)
	if got.Vigente != nil || len(got.Historia) != 2 || got.Historia[0].Id != nuevo.Id || got.Historia[1].Id != alta.Id ||
		*got.Historia[0].CausaCierre != "quitado" {
		t.Fatalf("GET tras DELETE = %+v; quiere sin vigente y 2 vigencias, la más reciente primero", got)
	}
	var filas int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM catalogos.enlace_motive`).Scan(&filas); err != nil || filas != 2 {
		t.Fatalf("filas en enlace_motive = %d (%v); quiere 2: nunca se borra", filas, err)
	}

	// Sin enlace vigente: DELETE y PUT dan 404; el POST vuelve a crear (alta).
	if status, _ = pedir(t, mux, http.MethodDelete, ruta, ""); status != http.StatusNotFound {
		t.Fatalf("DELETE sin enlace: %d; quiere 404", status)
	}
	if status, _ = pedir(t, mux, http.MethodPut, ruta, cuerpoEnlace("M-300")); status != http.StatusNotFound {
		t.Fatalf("PUT sin enlace: %d; quiere 404", status)
	}
	if status, cuerpo = pedir(t, mux, http.MethodPost, ruta, cuerpoEnlace("M-100")); status != http.StatusCreated {
		t.Fatalf("POST tras quitar (el vehicle_id vuelve a estar libre): %d %s; quiere 201", status, cuerpo)
	}
	if evs = eventosEnlace(t, ctx, admin); len(evs) != 5 || evs[4].Msg.Causa != "alta" {
		t.Fatalf("tras re-crear: %d eventos; quiere 5 con `alta` al final", len(evs))
	}
}

// TestEnlaceMotiveReglas cubre las dos restricciones únicas por HTTP y a nivel
// de base, y que ninguna regla rota publique eventos.
func TestEnlaceMotiveReglas(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	m := moduloConCatalogos(t, ctx)
	admin, closeAdmin := dbtest.AdminConn(t, ctx)
	defer closeAdmin()
	mux := http.NewServeMux()
	m.Routes(mux)
	a, b := nuevoVehiculo(t, ctx, m, "A"), nuevoVehiculo(t, ctx, m, "B")

	if status, cuerpo := pedir(t, mux, http.MethodPost, rutaEnlace(a), cuerpoEnlace("M-1")); status != http.StatusCreated {
		t.Fatalf("POST a: %d %s", status, cuerpo)
	}
	conflictos := []struct{ nombre, metodo, ruta, vehicleID string }{
		{"el vehículo ya tiene enlace", http.MethodPost, rutaEnlace(a), "M-2"},
		{"el vehículo ya tiene enlace (mismo vehicle_id)", http.MethodPost, rutaEnlace(a), "M-1"},
		{"vehicle_id enlazado a otro vehículo (POST)", http.MethodPost, rutaEnlace(b), "M-1"},
	}
	for _, c := range conflictos {
		if status, cuerpo := pedir(t, mux, c.metodo, c.ruta, cuerpoEnlace(c.vehicleID)); status != http.StatusConflict {
			t.Errorf("%s: %d %s; quiere 409", c.nombre, status, cuerpo)
		}
	}
	if status, cuerpo := pedir(t, mux, http.MethodPost, rutaEnlace(b), cuerpoEnlace("M-2")); status != http.StatusCreated {
		t.Fatalf("POST b: %d %s", status, cuerpo)
	}
	// PUT de b a un vehicle_id que a tiene vigente: 409; y nada cambió.
	if status, cuerpo := pedir(t, mux, http.MethodPut, rutaEnlace(b), cuerpoEnlace("M-1")); status != http.StatusConflict {
		t.Errorf("PUT a vehicle_id de otro vehículo: %d %s; quiere 409", status, cuerpo)
	}
	if got := pedirEnlaceMotive(t, mux, rutaEnlace(b)); got.Vigente == nil || got.Vigente.VehicleId != "M-2" || len(got.Historia) != 0 {
		t.Errorf("tras el 409 el enlace de b cambió: %+v", got)
	}
	if n := len(eventosEnlace(t, ctx, admin)); n != 2 {
		t.Errorf("los rechazos no publican: %d eventos; quiere 2 (las dos altas)", n)
	}

	// Un vehicle_id liberado por un cambio se puede tomar: a pasa de M-1 a M-3 y b toma M-1.
	if status, cuerpo := pedir(t, mux, http.MethodPut, rutaEnlace(a), cuerpoEnlace("M-3")); status != http.StatusOK {
		t.Fatalf("PUT a: %d %s", status, cuerpo)
	}
	if status, cuerpo := pedir(t, mux, http.MethodPut, rutaEnlace(b), cuerpoEnlace("M-1")); status != http.StatusOK {
		t.Fatalf("PUT b a M-1 (liberado): %d %s; quiere 200", status, cuerpo)
	}

	// Red de la base: las restricciones se sostienen aunque el caso de uso no las vea.
	insertar := func(vehiculo uuid.UUID, vehicleID string, hasta string) error {
		causaCierre := "NULL"
		if hasta != "NULL" {
			causaCierre = "'quitado'"
		}
		_, err := admin.Exec(ctx, fmt.Sprintf(`
			INSERT INTO catalogos.enlace_motive (enlace_id, vehicle_id, vehiculo_id, vigente_desde, vigente_hasta, causa, causa_cierre)
			VALUES (gen_random_uuid(), $1, $2, '2026-01-01', %s, 'alta', %s)`, hasta, causaCierre), vehicleID, vehiculo)
		return err
	}
	c := nuevoVehiculo(t, ctx, m, "C")
	err := insertar(a, "OTRO", "NULL") // a ya tiene vigente
	if pg := (*pgconn.PgError)(nil); !asPg(err, &pg) || pg.Code != "23505" || pg.ConstraintName != "un_enlace_motive_vigente_por_vehiculo" {
		t.Errorf("segundo vigente del mismo vehículo: %v; quiere 23505 en un_enlace_motive_vigente_por_vehiculo", err)
	}
	err = insertar(c, "M-3", "NULL") // M-3 ya es vigente de a
	if pg := (*pgconn.PgError)(nil); !asPg(err, &pg) || pg.Code != "23505" || pg.ConstraintName != "un_enlace_motive_vigente_por_vehicle_id" {
		t.Errorf("segundo vigente del mismo vehicle_id: %v; quiere 23505 en un_enlace_motive_vigente_por_vehicle_id", err)
	}
	if err := insertar(a, "M-3", "'2026-02-01'"); err != nil { // cerradas no cuentan
		t.Errorf("una vigencia cerrada no choca con las vigentes: %v", err)
	}
	if err := insertar(c, "X", "'2026-01-01'"); err == nil { // [desde, hasta) vacío
		t.Error("vigente_hasta == vigente_desde debe rechazarse (intervalo vacío)")
	}
	if _, err := admin.Exec(ctx, `UPDATE catalogos.enlace_motive SET causa_cierre = 'quitado' WHERE vigente_hasta IS NULL`); err == nil {
		t.Error("causa_cierre sin vigente_hasta debe rechazarse")
	}
}

func asPg(err error, dst **pgconn.PgError) bool {
	for e := err; e != nil; {
		if pg, ok := e.(*pgconn.PgError); ok {
			*dst = pg
			return true
		}
		u, ok := e.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		e = u.Unwrap()
	}
	return false
}

// TestEnlaceMotivePrecedencia fija el orden de los errores: 400 (vehicle_id),
// 404 vehículo, 409 inactivo, y recién entonces las reglas del enlace.
func TestEnlaceMotivePrecedencia(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	m := moduloConCatalogos(t, ctx)
	admin, closeAdmin := dbtest.AdminConn(t, ctx)
	defer closeAdmin()
	mux := http.NewServeMux()
	m.Routes(mux)
	activo := nuevoVehiculo(t, ctx, m, "ACT")
	baja := nuevoVehiculo(t, ctx, m, "BAJA")
	inactiva := catclient.VehiculoCambiosEstadoInactiva
	if _, err := m.Comandos().ActualizarVehiculo(ctx, baja, catclient.VehiculoCambios{Estado: &inactiva}); err != nil {
		t.Fatalf("dar de baja: %v", err)
	}
	if status, _ := pedir(t, mux, http.MethodPost, rutaEnlace(activo), cuerpoEnlace("M-OCUPADO")); status != http.StatusCreated {
		t.Fatal("alta de M-OCUPADO")
	}
	inexistente := uuid.New()

	// 400: vehicle_id vacío, con espacios (incluidos los Unicode), ausente o cuerpo roto.
	for _, v := range []string{"", " ", "a b", "a\tb", "a\nb", "a\u00a0b", "\u00a0", "a\u2003b", "a\u3000b", "\ufeffx"} {
		for _, metodo := range []string{http.MethodPost, http.MethodPut} {
			for _, id := range []uuid.UUID{activo, baja, inexistente} { // 400 gana al 404 y al 409
				if status, cuerpo := pedir(t, mux, metodo, rutaEnlace(id), cuerpoEnlace(v)); status != http.StatusBadRequest {
					t.Errorf("%s vehicle_id %q: %d %s; quiere 400", metodo, v, status, cuerpo)
				}
			}
		}
	}
	for _, cuerpo := range []string{`{}`, `no json`, `{"vehicle_id":5}`, `{"vehicle_id":null}`, ``} {
		if status, resp := pedir(t, mux, http.MethodPost, rutaEnlace(activo), cuerpo); status != http.StatusBadRequest {
			t.Errorf("POST cuerpo %q: %d %s; quiere 400", cuerpo, status, resp)
		}
	}
	// id de ruta que no es uuid.
	for _, metodo := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
		if status, _ := pedir(t, mux, metodo, "/api/v1/vehiculos/no-es-uuid/enlace-motive", cuerpoEnlace("x")); status != http.StatusBadRequest {
			t.Errorf("%s con id inválido: %d; quiere 400", metodo, status)
		}
	}

	// 404: el vehículo no existe, en todas las operaciones.
	for _, metodo := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
		if status, cuerpo := pedir(t, mux, metodo, rutaEnlace(inexistente), cuerpoEnlace("M-9")); status != http.StatusNotFound {
			t.Errorf("%s vehículo inexistente: %d %s; quiere 404", metodo, status, cuerpo)
		}
	}

	// 409 inactivo: gana a las reglas del enlace (vehicle_id ocupado) y se dice por qué.
	for _, metodo := range []string{http.MethodPost, http.MethodPut} {
		for _, v := range []string{"M-LIBRE", "M-OCUPADO"} {
			status, cuerpo := pedir(t, mux, metodo, rutaEnlace(baja), cuerpoEnlace(v))
			if status != http.StatusConflict || !contiene(cuerpo, "inactivo") {
				t.Errorf("%s vehículo inactivo (%s): %d %s; quiere 409 por inactivo", metodo, v, status, cuerpo)
			}
		}
	}
	// Con el vehículo activo, el mismo vehicle_id ocupado es 409 por otra razón.
	status, cuerpo := pedir(t, mux, http.MethodPost, rutaEnlace(nuevoVehiculo(t, ctx, m, "OTRO")), cuerpoEnlace("M-OCUPADO"))
	if status != http.StatusConflict || !contiene(cuerpo, "ya está enlazado") {
		t.Errorf("vehicle_id ocupado: %d %s; quiere 409 por vehicle_id enlazado", status, cuerpo)
	}
	// Un inactivo sin enlace se puede LEER y su DELETE es 404 (no hay vigencia), no 409.
	if got := pedirEnlaceMotive(t, mux, rutaEnlace(baja)); got.Vigente != nil {
		t.Errorf("GET de un inactivo sin enlace: %+v", got)
	}
	if status, _ = pedir(t, mux, http.MethodDelete, rutaEnlace(baja), ""); status != http.StatusNotFound {
		t.Errorf("DELETE de un inactivo sin enlace: %d; quiere 404", status)
	}
	if n := len(eventosEnlace(t, ctx, admin)); n != 1 {
		t.Errorf("los errores no publican: %d eventos; quiere 1 (el alta de M-OCUPADO)", n)
	}

	// Fachada en proceso: misma categoría que HTTP (I3).
	cmd := m.Comandos()
	casos := []struct {
		nombre string
		err    error
		quiere platformerrors.Category
	}{
		{"vacío", func() error { _, e := cmd.CrearEnlaceMotive(ctx, activo, catclient.EnlaceMotiveEntrada{}); return e }(), platformerrors.CategoryValidacion},
		{"NBSP", func() error {
			_, e := cmd.CambiarEnlaceMotive(ctx, activo, catclient.EnlaceMotiveEntrada{VehicleId: "a\u00a0b"})
			return e
		}(), platformerrors.CategoryValidacion},
		{"inexistente", func() error {
			_, e := cmd.CrearEnlaceMotive(ctx, inexistente, catclient.EnlaceMotiveEntrada{VehicleId: "z"})
			return e
		}(), platformerrors.CategoryNoEncontrado},
		{"inactivo", func() error {
			_, e := cmd.CrearEnlaceMotive(ctx, baja, catclient.EnlaceMotiveEntrada{VehicleId: "z"})
			return e
		}(), platformerrors.CategoryConflicto},
		{"ya enlazado", func() error {
			_, e := cmd.CrearEnlaceMotive(ctx, activo, catclient.EnlaceMotiveEntrada{VehicleId: "z"})
			return e
		}(), platformerrors.CategoryConflicto},
		{"quitar inexistente", cmd.QuitarEnlaceMotive(ctx, inexistente), platformerrors.CategoryNoEncontrado},
		{"quitar sin enlace", cmd.QuitarEnlaceMotive(ctx, baja), platformerrors.CategoryNoEncontrado},
		{"obtener inexistente", func() error { _, e := m.Consultas().ObtenerEnlaceMotiveVehiculo(ctx, inexistente); return e }(), platformerrors.CategoryNoEncontrado},
		{"cursor", func() error {
			c := "no-es-id"
			_, e := m.Consultas().ListarEnlacesMotive(ctx, &c, true)
			return e
		}(), platformerrors.CategoryValidacion},
	}
	for _, c := range casos {
		if got := platformerrors.AsCategory(c.err); c.err == nil || got != c.quiere {
			t.Errorf("fachada %s: %v (categoría %v); quiere %v", c.nombre, c.err, got, c.quiere)
		}
	}
	// Y la fachada feliz coincide con HTTP: cambiar devuelve la vigencia nueva.
	en, err := cmd.CambiarEnlaceMotive(ctx, activo, catclient.EnlaceMotiveEntrada{VehicleId: "M-NUEVO"})
	if err != nil || en.VehicleId != "M-NUEVO" || en.VigenteHasta != nil {
		t.Fatalf("fachada Cambiar: %+v %v", en, err)
	}
	v, err := m.Consultas().ObtenerEnlaceMotiveVehiculo(ctx, activo)
	if err != nil || v.Vigente == nil || v.Vigente.Id != en.Id || len(v.Historia) != 1 {
		t.Fatalf("fachada Obtener: %+v %v", v, err)
	}
	if err := cmd.QuitarEnlaceMotive(ctx, activo); err != nil {
		t.Fatalf("fachada Quitar: %v", err)
	}
}

func contiene(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestEnlaceMotiveBajaDelVehiculo: pasar a inactiva cierra el enlace en la misma
// tx y publica; reactivar no lo restituye (DEC-163 #10).
func TestEnlaceMotiveBajaDelVehiculo(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	m := moduloConCatalogos(t, ctx)
	admin, closeAdmin := dbtest.AdminConn(t, ctx)
	defer closeAdmin()
	mux := http.NewServeMux()
	m.Routes(mux)
	vid, otro := nuevoVehiculo(t, ctx, m, "V"), nuevoVehiculo(t, ctx, m, "W")
	inactiva, activa := catclient.VehiculoCambiosEstadoInactiva, catclient.VehiculoCambiosEstadoActiva
	patch := func(id uuid.UUID, estado string) {
		t.Helper()
		if status, cuerpo := pedir(t, mux, http.MethodPatch, "/api/v1/vehiculos/"+id.String(), `{"estado":"`+estado+`"}`); status != http.StatusOK {
			t.Fatalf("PATCH %s: %d %s", estado, status, cuerpo)
		}
	}

	// Baja de un vehículo SIN enlace: ningún evento de enlace.
	patch(otro, string(inactiva))
	if n := len(eventosEnlace(t, ctx, admin)); n != 0 {
		t.Fatalf("baja sin enlace publicó %d eventos de enlace", n)
	}

	_, cuerpo := pedir(t, mux, http.MethodPost, rutaEnlace(vid), cuerpoEnlace("M-7"))
	enlace := decodificarEnlace(t, cuerpo)
	patch(vid, string(inactiva))

	got := pedirEnlaceMotive(t, mux, rutaEnlace(vid))
	if got.Vigente != nil || len(got.Historia) != 1 || got.Historia[0].Id != enlace.Id ||
		got.Historia[0].CausaCierre == nil || *got.Historia[0].CausaCierre != "baja_vehiculo" || got.Historia[0].VigenteHasta == nil {
		t.Fatalf("tras la baja: %+v; quiere sin vigente y la vigencia cerrada por baja_vehiculo", got)
	}
	evs := eventosEnlace(t, ctx, admin)
	if len(evs) != 2 || evs[1].AgregadoID != enlace.Id.String() || evs[1].Msg.Causa != "baja_vehiculo" || evs[1].Msg.VigenteHasta == nil ||
		!evs[1].Msg.CambiadoEn.AsTime().Equal(evs[1].Msg.VigenteHasta.AsTime()) {
		t.Fatalf("eventos tras la baja = %d, último %+v", len(evs), evs[len(evs)-1].Msg)
	}
	// El vehículo quedó en su nueva versión inactiva y el cierre usa el mismo instante.
	var version int
	var desde time.Time
	if err := admin.QueryRow(ctx, `SELECT version, vigente_desde FROM catalogos.vehiculo WHERE id = $1 AND vigente_hasta IS NULL`, vid).Scan(&version, &desde); err != nil || version != 2 {
		t.Fatalf("versión del vehículo = %d (%v); quiere 2", version, err)
	}
	if !evs[1].Msg.VigenteHasta.AsTime().Equal(desde) {
		t.Errorf("el enlace se cerró en %v; la baja del vehículo rige desde %v", evs[1].Msg.VigenteHasta.AsTime(), desde)
	}

	// Reactivar no restituye: sigue sin enlace y sin eventos nuevos.
	patch(vid, string(activa))
	if got = pedirEnlaceMotive(t, mux, rutaEnlace(vid)); got.Vigente != nil || len(got.Historia) != 1 {
		t.Fatalf("tras reactivar: %+v; quiere sin vigente", got)
	}
	if n := len(eventosEnlace(t, ctx, admin)); n != 2 {
		t.Fatalf("reactivar publicó eventos de enlace: %d; quiere 2", n)
	}
	// Una persona lo vuelve a crear (alta) y otro PATCH activa→activa no lo toca.
	if status, cuerpo := pedir(t, mux, http.MethodPost, rutaEnlace(vid), cuerpoEnlace("M-7")); status != http.StatusCreated {
		t.Fatalf("re-crear tras reactivar: %d %s", status, cuerpo)
	}
	patch(vid, string(activa))
	if got = pedirEnlaceMotive(t, mux, rutaEnlace(vid)); got.Vigente == nil {
		t.Fatal("un PATCH que no da de baja no debe cerrar el enlace")
	}
}

// TestEnlaceMotiveAltasConcurrentes: ocho altas simultáneas del mismo vehicle_id
// sobre vehículos distintos dejan un solo enlace y un solo evento.
func TestEnlaceMotiveAltasConcurrentes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	m := moduloConCatalogos(t, ctx)
	admin, closeAdmin := dbtest.AdminConn(t, ctx)
	defer closeAdmin()
	mux := http.NewServeMux()
	m.Routes(mux)

	const n = 8
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ids[i] = nuevoVehiculo(t, ctx, m, fmt.Sprint("C", i))
	}
	codigos := make([]int, n)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codigos[i], _ = pedir(t, mux, http.MethodPost, rutaEnlace(ids[i]), cuerpoEnlace("M-CARRERA"))
		}()
	}
	wg.Wait()
	creados, conflictos := 0, 0
	for _, c := range codigos {
		switch c {
		case http.StatusCreated:
			creados++
		case http.StatusConflict:
			conflictos++
		}
	}
	if creados != 1 || conflictos != n-1 {
		t.Fatalf("códigos %v; quiere un 201 y %d 409", codigos, n-1)
	}
	if evs := eventosEnlace(t, ctx, admin); len(evs) != 1 {
		t.Fatalf("%d eventos; quiere 1", len(evs))
	}

	// Alta y baja del mismo vehículo a la vez: el resultado es consistente (o
	// quedó enlazado y activo, o inactivo y sin enlace vigente), nunca inactivo con enlace.
	for i := 0; i < 10; i++ {
		v := nuevoVehiculo(t, ctx, m, fmt.Sprint("B", i))
		inactiva := catclient.VehiculoCambiosEstadoInactiva
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = m.Comandos().CrearEnlaceMotive(ctx, v, catclient.EnlaceMotiveEntrada{VehicleId: fmt.Sprint("M-B", i)})
		}()
		go func() {
			defer wg.Done()
			_, _ = m.Comandos().ActualizarVehiculo(ctx, v, catclient.VehiculoCambios{Estado: &inactiva})
		}()
		wg.Wait()
		var huerfanos int
		if err := admin.QueryRow(ctx, `
			SELECT count(*) FROM catalogos.enlace_motive e
			  JOIN catalogos.vehiculo v ON v.id = e.vehiculo_id AND v.vigente_hasta IS NULL
			 WHERE e.vigente_hasta IS NULL AND v.estado = 'inactiva'`).Scan(&huerfanos); err != nil || huerfanos != 0 {
			t.Fatalf("ronda %d: %d enlaces vigentes de vehículos inactivos (%v)", i, huerfanos, err)
		}
	}
}

// TestEnlaceMotiveListar: orden por enlace_id, cursor, solo_vigentes por defecto.
func TestEnlaceMotiveListar(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	m := moduloConCatalogos(t, ctx)
	mux := http.NewServeMux()
	m.Routes(mux)

	const total = 53 // más que una página (50)
	vids := make([]uuid.UUID, total)
	for i := range vids {
		vids[i] = nuevoVehiculo(t, ctx, m, fmt.Sprint("L", i))
		if _, err := m.Comandos().CrearEnlaceMotive(ctx, vids[i], catclient.EnlaceMotiveEntrada{VehicleId: fmt.Sprint("M-L", i)}); err != nil {
			t.Fatalf("enlazar %d: %v", i, err)
		}
	}
	// Dos vigencias cerradas: una por cambio y otra por quitar.
	if _, err := m.Comandos().CambiarEnlaceMotive(ctx, vids[0], catclient.EnlaceMotiveEntrada{VehicleId: "M-L0-bis"}); err != nil {
		t.Fatalf("cambiar: %v", err)
	}
	if err := m.Comandos().QuitarEnlaceMotive(ctx, vids[1]); err != nil {
		t.Fatalf("quitar: %v", err)
	}
	vigentes := total - 1 // todas menos la quitada; el cambio de vids[0] cierra una y abre otra
	todas := total + 1    // las altas más la apertura del cambio

	recorrer := func(query string) []catclient.EnlaceMotive {
		var out []catclient.EnlaceMotive
		cursor := ""
		for paginas := 0; paginas < 5; paginas++ {
			ruta := "/api/v1/enlaces-motive?" + query
			if cursor != "" {
				ruta += "&cursor=" + cursor
			}
			status, cuerpo := pedir(t, mux, http.MethodGet, ruta, "")
			if status != http.StatusOK {
				t.Fatalf("GET %s: %d %s", ruta, status, cuerpo)
			}
			var pag catclient.PaginaEnlacesMotive
			if err := json.Unmarshal([]byte(cuerpo), &pag); err != nil {
				t.Fatalf("decodificar página: %v", err)
			}
			if len(pag.Items) > 50 {
				t.Fatalf("página de %d; máximo 50", len(pag.Items))
			}
			out = append(out, pag.Items...)
			if pag.CursorSiguiente == nil {
				return out
			}
			cursor = *pag.CursorSiguiente
		}
		t.Fatal("el cursor no termina")
		return nil
	}
	ordenado := func(items []catclient.EnlaceMotive) {
		t.Helper()
		vistos := map[uuid.UUID]bool{}
		for i, e := range items {
			if vistos[e.Id] {
				t.Fatalf("enlace %s repetido entre páginas", e.Id)
			}
			vistos[e.Id] = true
			if i > 0 && items[i-1].Id.String() >= e.Id.String() {
				t.Fatalf("orden roto en %d: %s antes de %s", i, items[i-1].Id, e.Id)
			}
		}
	}

	porDefecto := recorrer("")
	ordenado(porDefecto)
	if len(porDefecto) != vigentes {
		t.Fatalf("por defecto %d enlaces; quiere %d vigentes", len(porDefecto), vigentes)
	}
	for _, e := range porDefecto {
		if e.VigenteHasta != nil || e.CausaCierre != nil {
			t.Fatalf("por defecto solo vigentes; vino %+v", e)
		}
	}
	if explicito := recorrer("solo_vigentes=true"); len(explicito) != vigentes {
		t.Fatalf("solo_vigentes=true: %d; quiere %d", len(explicito), vigentes)
	}
	con := recorrer("solo_vigentes=false")
	ordenado(con)
	if len(con) != todas {
		t.Fatalf("solo_vigentes=false: %d; quiere %d", len(con), todas)
	}

	for _, ruta := range []string{"/api/v1/enlaces-motive?solo_vigentes=quizas", "/api/v1/enlaces-motive?solo_vigentes=1", "/api/v1/enlaces-motive?cursor=no-es-id"} {
		if status, cuerpo := pedir(t, mux, http.MethodGet, ruta, ""); status != http.StatusBadRequest {
			t.Errorf("GET %s: %d %s; quiere 400", ruta, status, cuerpo)
		}
	}
	// Página vacía: items [] y cursor_siguiente null (no omitidos).
	if status, cuerpo := pedir(t, mux, http.MethodGet, "/api/v1/enlaces-motive?cursor=ffffffff-ffff-ffff-ffff-ffffffffffff", ""); status != http.StatusOK ||
		!contiene(cuerpo, `"items":[]`) || !contiene(cuerpo, `"cursor_siguiente":null`) {
		t.Errorf("página vacía: %d %q", status, cuerpo)
	}
}

// TestEnlaceMotiveCursorNoCanonico: un cursor `urn:uuid:…` (que uuid.Parse acepta
// y el `::uuid` de Postgres no) es 400, no 500.
func TestEnlaceMotiveCursorNoCanonico(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	m := moduloConCatalogos(t, ctx)
	mux := http.NewServeMux()
	m.Routes(mux)
	const u = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	for _, c := range []string{"urn:uuid:" + u, "{" + u + "}"} {
		if status, cuerpo := pedir(t, mux, http.MethodGet, "/api/v1/enlaces-motive?cursor="+c, ""); status != http.StatusBadRequest {
			t.Errorf("cursor %q: %d %s; quiere 400", c, status, cuerpo)
		}
	}
	if status, cuerpo := pedir(t, mux, http.MethodGet, "/api/v1/enlaces-motive?cursor="+u, ""); status != http.StatusOK {
		t.Errorf("cursor canónico: %d %s; quiere 200", status, cuerpo)
	}
}

// TestEnlaceMotiveCambiarQuitarContraBaja: Cambiar o Quitar contra la baja del
// mismo vehículo a la vez terminan consistentes: nunca un vehículo inactivo con
// enlace vigente, y cada vigencia se cierra una sola vez (un evento de cierre).
func TestEnlaceMotiveCambiarQuitarContraBaja(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	m := moduloConCatalogos(t, ctx)
	admin, closeAdmin := dbtest.AdminConn(t, ctx)
	defer closeAdmin()
	inactiva := catclient.VehiculoCambiosEstadoInactiva
	for i := 0; i < 10; i++ {
		for _, op := range []string{"cambiar", "quitar"} {
			v := nuevoVehiculo(t, ctx, m, fmt.Sprint(op, i))
			if _, err := m.Comandos().CrearEnlaceMotive(ctx, v, catclient.EnlaceMotiveEntrada{VehicleId: fmt.Sprint("M-", op, i)}); err != nil {
				t.Fatalf("crear: %v", err)
			}
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				if op == "cambiar" {
					_, _ = m.Comandos().CambiarEnlaceMotive(ctx, v, catclient.EnlaceMotiveEntrada{VehicleId: fmt.Sprint("M2-", op, i)})
				} else {
					_ = m.Comandos().QuitarEnlaceMotive(ctx, v)
				}
			}()
			go func() {
				defer wg.Done()
				_, _ = m.Comandos().ActualizarVehiculo(ctx, v, catclient.VehiculoCambios{Estado: &inactiva})
			}()
			wg.Wait()
			var huerfanos, abiertas int
			if err := admin.QueryRow(ctx, `
				SELECT count(*) FROM catalogos.enlace_motive e
				  JOIN catalogos.vehiculo ve ON ve.id = e.vehiculo_id AND ve.vigente_hasta IS NULL
				 WHERE e.vehiculo_id = $1 AND e.vigente_hasta IS NULL AND ve.estado = 'inactiva'`, v).Scan(&huerfanos); err != nil || huerfanos != 0 {
				t.Fatalf("%s ronda %d: %d enlaces vigentes de un vehículo inactivo (%v)", op, i, huerfanos, err)
			}
			if err := admin.QueryRow(ctx, `SELECT count(*) FROM catalogos.enlace_motive WHERE vehiculo_id = $1 AND vigente_hasta IS NULL`, v).Scan(&abiertas); err != nil || abiertas > 1 {
				t.Fatalf("%s ronda %d: %d vigencias abiertas (%v)", op, i, abiertas, err)
			}
			var repetidos int
			if err := admin.QueryRow(ctx, `
				SELECT count(*) FROM (SELECT payload->>'enlace_id' FROM catalogos.outbox
				 WHERE tipo = 'enlace_motive.cambiado' AND payload->>'vehiculo_id' = $1 AND payload ? 'vigente_hasta'
				 GROUP BY 1 HAVING count(*) > 1) x`, v.String()).Scan(&repetidos); err != nil || repetidos != 0 {
				t.Fatalf("%s ronda %d: %d vigencias con más de un cierre (%v)", op, i, repetidos, err)
			}
		}
	}
}

// TestEnlaceMotiveCierrePosteriorALaRepublicacion: el cierre posterior a una
// republicación lleva cambiado_en MAYOR que el del aviso `republicacion` (que es
// el vigente_desde original). Así, aunque una republicación concurrente con el
// cierre quede en la outbox DESPUÉS del cierre, el consumidor la descarta por
// (enlace_id, cambiado_en más reciente), como manda el contrato.
func TestEnlaceMotiveCierrePosteriorALaRepublicacion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	m := moduloConCatalogos(t, ctx)
	admin, closeAdmin := dbtest.AdminConn(t, ctx)
	defer closeAdmin()
	v := nuevoVehiculo(t, ctx, m, "R")
	if _, err := m.Comandos().CrearEnlaceMotive(ctx, v, catclient.EnlaceMotiveEntrada{VehicleId: "M-R"}); err != nil {
		t.Fatalf("crear: %v", err)
	}
	repo := enlaces.NewRepositorio(poolDePrueba(t, ctx))
	if n, err := repo.Republicar(ctx); err != nil || n != 1 {
		t.Fatalf("republicar: %d %v; quiere 1", n, err)
	}
	time.Sleep(5 * time.Millisecond)
	if err := m.Comandos().QuitarEnlaceMotive(ctx, v); err != nil {
		t.Fatalf("quitar: %v", err)
	}
	var republicacion, cierre *evEnlace
	evs := eventosEnlace(t, ctx, admin)
	for i := range evs {
		switch evs[i].Msg.Causa {
		case "republicacion":
			republicacion = &evs[i]
		case "quitado":
			cierre = &evs[i]
		}
	}
	if republicacion == nil || cierre == nil {
		t.Fatalf("faltan eventos: %d en total", len(evs))
	}
	if !cierre.Msg.CambiadoEn.AsTime().After(republicacion.Msg.CambiadoEn.AsTime()) {
		t.Fatalf("cierre cambiado_en %v no es posterior al de la republicación %v",
			cierre.Msg.CambiadoEn.AsTime(), republicacion.Msg.CambiadoEn.AsTime())
	}
}
