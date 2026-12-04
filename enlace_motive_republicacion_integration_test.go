package catalogos_test

import (
	"context"
	"testing"
	"time"

	catclient "github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/catalogos"
	catalogos "github.com/AI27-Tech/pf-svc-catalogos"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/dbtest"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/enlaces"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestEnlaceMotiveRepublicacion: al arrancar se republican solo las vigencias
// abiertas, con causa `republicacion` y el cambiado_en ORIGINAL (nunca now()), y
// repetirla no apila avisos ni cambia lo que ve el consumidor.
func TestEnlaceMotiveRepublicacion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pub := &publicadorRegistro{}
	m := moduloConDeps(t, ctx, catalogos.Deps{BusPublisher: pub})
	admin, closeAdmin := dbtest.AdminConn(t, ctx)
	defer closeAdmin()
	cmd := m.Comandos()
	enlazar := func(economico, vehicleID string) catclient.Id {
		t.Helper()
		v := nuevoVehiculo(t, ctx, m, economico)
		if _, err := cmd.CrearEnlaceMotive(ctx, v, catclient.EnlaceMotiveEntrada{VehicleId: vehicleID}); err != nil {
			t.Fatalf("enlazar %s: %v", vehicleID, err)
		}
		return v
	}
	a := enlazar("A", "M-A")          // vigente desde el alta
	b := enlazar("B", "M-B")          // cambiado: queda abierta la segunda vigencia
	c := enlazar("C", "M-C")          // quitado: no tiene vigencia abierta
	d := enlazar("D", "M-D")          // dado de baja: tampoco
	time.Sleep(20 * time.Millisecond) // que "ahora" difiera claramente de los cambiado_en originales
	if _, err := cmd.CambiarEnlaceMotive(ctx, b, catclient.EnlaceMotiveEntrada{VehicleId: "M-B2"}); err != nil {
		t.Fatalf("cambiar: %v", err)
	}
	if err := cmd.QuitarEnlaceMotive(ctx, c); err != nil {
		t.Fatalf("quitar: %v", err)
	}
	inactiva := catclient.VehiculoCambiosEstadoInactiva
	if _, err := cmd.ActualizarVehiculo(ctx, d, catclient.VehiculoCambios{Estado: &inactiva}); err != nil {
		t.Fatalf("baja: %v", err)
	}
	organicos := len(eventosEnlace(t, ctx, admin)) // 4 altas + cierre y apertura + quitado + baja = 8
	if organicos != 8 {
		t.Fatalf("eventos orgánicos = %d; quiere 8", organicos)
	}

	// Lo vigente en BD: lo que debe republicarse, con su vigente_desde original.
	type vigente struct{ enlace, vehicleID string }
	esperados := map[vigente]time.Time{}
	rows, err := admin.Query(ctx, `SELECT enlace_id::text, vehicle_id, vigente_desde FROM catalogos.enlace_motive WHERE vigente_hasta IS NULL`)
	if err != nil {
		t.Fatalf("leer vigentes: %v", err)
	}
	for rows.Next() {
		var k vigente
		var desde time.Time
		if err := rows.Scan(&k.enlace, &k.vehicleID, &desde); err != nil {
			t.Fatalf("scan: %v", err)
		}
		esperados[k] = desde
	}
	rows.Close()
	if len(esperados) != 2 {
		t.Fatalf("vigentes en BD = %v; quiere solo M-A y M-B2", esperados)
	}

	// El worker del módulo es el que dispara la republicación: no está listo hasta
	// que termina y su Run bloquea hasta que se cancele el contexto.
	rep := m.Workers()[1]
	if err := rep.Ready(ctx); err == nil {
		t.Fatal("antes de Run, Ready debe fallar: el estado inicial aún no se siembra")
	}
	antes := time.Now().UTC()
	runCtx, stop := context.WithCancel(ctx)
	hecho := make(chan error, 1)
	go func() { hecho <- rep.Run(runCtx) }()
	for rep.Ready(ctx) != nil && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-hecho:
		t.Fatalf("Run terminó antes de cancelar: %v", err)
	default:
	}

	republicados := func() []evEnlace {
		var out []evEnlace
		for _, e := range eventosEnlace(t, ctx, admin) {
			if e.Msg.Causa == "republicacion" {
				out = append(out, e)
			}
		}
		return out
	}
	verificar := func(evs []evEnlace, quiere int) {
		t.Helper()
		if len(evs) != quiere {
			t.Fatalf("%d eventos de republicación; quiere %d", len(evs), quiere)
		}
		vistos := map[vigente]bool{}
		for _, e := range evs {
			k := vigente{e.AgregadoID, e.Msg.VehicleId}
			desde, ok := esperados[k]
			if !ok {
				t.Fatalf("se republicó %v, que no es una vigencia abierta (esperadas %v)", k, esperados)
			}
			vistos[k] = true
			if e.Version != 1 || e.Msg.VigenteHasta != nil || !e.Msg.VigenteDesde.AsTime().Equal(desde) {
				t.Errorf("evento %+v: debe llevar la fila abierta completa", e.Msg)
			}
			// cambiado_en es el ORIGINAL (el de la apertura), no el instante de republicar.
			if !e.Msg.CambiadoEn.AsTime().Equal(desde) || !e.Msg.CambiadoEn.AsTime().Before(antes) {
				t.Errorf("cambiado_en = %v; quiere el original %v (anterior a %v)", e.Msg.CambiadoEn.AsTime(), desde, antes)
			}
			if e.OcurridoEn.Before(antes.Add(-time.Second)) {
				t.Errorf("ocurrido_en = %v; el hecho de republicar ocurre ahora", e.OcurridoEn)
			}
		}
		if len(vistos) != len(esperados) {
			t.Errorf("se republicaron %d de %d vigencias abiertas", len(vistos), len(esperados))
		}
	}
	verificar(republicados(), 2)

	// Repetirla mientras los avisos siguen pendientes no apila nada.
	repo := enlaces.NewRepositorio(poolDePrueba(t, ctx))
	if n, err := repo.Republicar(ctx); err != nil || n != 0 {
		t.Fatalf("segunda republicación con avisos pendientes: %d %v; quiere 0", n, err)
	}
	verificar(republicados(), 2)

	// Drenados al bus, se puede repetir: mismos (enlace_id, cambiado_en), así que
	// el consumidor idempotente por esa llave no ve nada nuevo.
	relayCtx, stopRelay := context.WithCancel(ctx)
	relayHecho := make(chan error, 1)
	go func() { relayHecho <- m.Workers()[0].Run(relayCtx) }()
	for len(pub.copia()) < organicos+2 && ctx.Err() == nil {
		time.Sleep(20 * time.Millisecond)
	}
	stopRelay()
	if err := <-relayHecho; err != nil {
		t.Fatalf("relay: %v", err)
	}
	if n, err := repo.Republicar(ctx); err != nil || n != 2 {
		t.Fatalf("republicación tras drenar: %d %v; quiere 2", n, err)
	}
	evs := republicados()
	verificar(evs, 4)
	pares := map[string]bool{}
	for _, e := range evs {
		pares[e.AgregadoID+"|"+e.Msg.CambiadoEn.AsTime().Format(time.RFC3339Nano)] = true
	}
	if len(pares) != 2 {
		t.Errorf("(enlace_id, cambiado_en) distintos = %d; quiere 2 aunque se republicó dos veces", len(pares))
	}

	// Una vigencia que se cerró después ya no se republica; la nueva sí, con su fecha.
	if _, err := cmd.CambiarEnlaceMotive(ctx, a, catclient.EnlaceMotiveEntrada{VehicleId: "M-A2"}); err != nil {
		t.Fatalf("cambiar a: %v", err)
	}
	var enlaceA string
	var desdeA time.Time
	if err := admin.QueryRow(ctx, `SELECT enlace_id::text, vigente_desde FROM catalogos.enlace_motive WHERE vehiculo_id = $1 AND vigente_hasta IS NULL`, a).Scan(&enlaceA, &desdeA); err != nil {
		t.Fatalf("leer nueva vigencia de a: %v", err)
	}
	// Vacía lo pendiente para que el dedupe no oculte nada, y republica.
	if _, err := admin.Exec(ctx, `UPDATE catalogos.outbox SET publicado = true WHERE NOT publicado`); err != nil {
		t.Fatalf("marcar publicados: %v", err)
	}
	if n, err := repo.Republicar(ctx); err != nil || n != 2 {
		t.Fatalf("republicación tras cambiar a: %d %v; quiere 2", n, err)
	}
	ultimos := republicados()[4:]
	vistaA := false
	for _, e := range ultimos {
		if e.AgregadoID == enlaceA {
			vistaA = true
			if e.Msg.VehicleId != "M-A2" || !e.Msg.CambiadoEn.AsTime().Equal(desdeA) {
				t.Errorf("republicación de la vigencia nueva de a = %+v; quiere M-A2 con cambiado_en %v", e.Msg, desdeA)
			}
		}
		if e.Msg.VehicleId == "M-A" {
			t.Errorf("se republicó la vigencia cerrada de a: %+v", e.Msg)
		}
	}
	if !vistaA {
		t.Error("no se republicó la vigencia abierta nueva de a")
	}

	stop()
	if err := <-hecho; err != nil {
		t.Fatalf("Run al cancelar: %v; quiere nil", err)
	}
}

// Sin BusPublisher no hay republicador: sin bus nadie consume y la outbox solo crecería.
func TestEnlaceMotiveSinBusNoRepublica(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if w := moduloConCatalogos(t, ctx).Workers(); len(w) != 0 {
		t.Fatalf("sin BusPublisher: %d workers; quiere 0", len(w))
	}
}

// poolDePrueba abre un segundo pool como svc_catalogos para ejercitar el
// repositorio de enlaces como lo haría un segundo arranque (otra réplica).
func poolDePrueba(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	pool, cerrar := dbtest.PoolAs(t, ctx, "svc_catalogos", "catalogos")
	t.Cleanup(cerrar)
	return pool
}
