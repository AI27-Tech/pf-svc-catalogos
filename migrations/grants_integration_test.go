package migrations_test

import (
	"context"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/AI27-Tech/pf-pkg-platform-go/inbox"
	"github.com/AI27-Tech/pf-pkg-platform-go/migrate"
	"github.com/AI27-Tech/pf-pkg-platform-go/outbox"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/dbtest"
	"github.com/AI27-Tech/pf-svc-catalogos/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	schema = "catalogos"
	role   = "svc_catalogos"
)

// TestGrants verifica el invariante I1 (ADR 17) para catalogos al nivel que
// cierra E0-T5: aislamiento por esquema y privilegio mínimo por tabla. Aplica
// las migraciones REALES (0001 estructura + 0002 grants, en orden de nombre)
// sobre una base efímera y comprueba, con escrituras reales ejecutadas como
// svc_catalogos, qué permite y qué rechaza Postgres.
//
// Prueba comportamiento observable: publica en el outbox con el publicador de
// platform-go, registra en el inbox con inbox.Registrar, marca como lo hace el
// relay, y afirma el error literal de Postgres en lo denegado.
//
// Se salta si CATALOGOS_TEST_DB no está definido (CI sin Postgres).
func TestGrants(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	admin, closeAdmin := dbtest.AdminConn(t, ctx)
	defer closeAdmin()

	// Esquema y rol ajenos, efímeros: representan "otro módulo" sin depender de
	// las migraciones de otro repo (la prueba cruzada real vive fuera, ver E0-T5).
	suffix := fmt.Sprintf("_e0t5_%d", time.Now().UnixNano())
	foreignSchema := "ajeno" + suffix
	foreignRole := "rol_ajeno" + suffix

	cleanup := func() {
		for _, s := range []string{schema, foreignSchema} {
			dbtest.Exec(t, ctx, admin, "DROP SCHEMA IF EXISTS "+pgx.Identifier{s}.Sanitize()+" CASCADE")
		}
		for _, r := range []string{role, foreignRole} {
			dbtest.Exec(t, ctx, admin, "DROP ROLE IF EXISTS "+pgx.Identifier{r}.Sanitize())
		}
	}
	cleanup()
	defer cleanup()

	applyMigrations(t, ctx, admin)

	// "Otro módulo": un esquema con una tabla, y un rol sin ningún GRANT.
	dbtest.Exec(t, ctx, admin, fmt.Sprintf("CREATE SCHEMA %s", foreignSchema))
	dbtest.Exec(t, ctx, admin, fmt.Sprintf("CREATE TABLE %s.dato (id int)", foreignSchema))
	dbtest.Exec(t, ctx, admin, fmt.Sprintf("CREATE ROLE %s NOLOGIN", foreignRole))
	// Una tabla creada DESPUÉS de 0002 (como haría una 0003) no debe heredar
	// privilegios por ALTER DEFAULT PRIVILEGES.
	dbtest.Exec(t, ctx, admin, "CREATE TABLE catalogos.tabla_futura (id int)")

	pool, closePool := dbtest.PoolAs(t, ctx, role, schema)
	defer closePool()

	// --- Lo que el caso de uso necesita: debe funcionar. ---
	clienteID := "11111111-1111-1111-1111-111111111111"
	mustExec(t, ctx, pool,
		fmt.Sprintf(`INSERT INTO catalogos.cliente (id, version, nombre, estado) VALUES ('%s', 1, 'n', 'activo')`, clienteID),
		"svc_catalogos debe poder insertar una versión de cliente")
	mustExec(t, ctx, pool,
		fmt.Sprintf(`UPDATE catalogos.cliente SET vigente_hasta = now() WHERE id = '%s' AND version = 1`, clienteID),
		"svc_catalogos debe poder cerrar la vigencia de una versión")
	custodioID := "44444444-4444-4444-4444-444444444444"
	mustExec(t, ctx, pool,
		fmt.Sprintf(`INSERT INTO catalogos.custodio (id, version, nombre, estado) VALUES ('%s', 1, 'n', 'activo')`, custodioID),
		"svc_catalogos debe poder insertar una versión de custodio")
	mustExec(t, ctx, pool,
		fmt.Sprintf(`UPDATE catalogos.custodio SET vigente_hasta = now() WHERE id = '%s' AND version = 1`, custodioID),
		"svc_catalogos debe poder cerrar la vigencia de un custodio")

	// Vehículo (0003/0004): mismo patrón de versionado por vigencia (P8).
	vehiculoID := "33333333-3333-3333-3333-333333333333"
	mustExec(t, ctx, pool,
		fmt.Sprintf(`INSERT INTO catalogos.vehiculo (id, version, tipo, estado, cliente_id) VALUES ('%s', 1, 'coche', 'activa', '%s')`, vehiculoID, clienteID),
		"svc_catalogos debe poder insertar una versión de vehículo")
	mustExec(t, ctx, pool,
		fmt.Sprintf(`UPDATE catalogos.vehiculo SET vigente_hasta = now() WHERE id = '%s' AND version = 1`, vehiculoID),
		"svc_catalogos debe poder cerrar la vigencia de un vehículo")
	mustExec(t, ctx, pool,
		`INSERT INTO catalogos.vehiculo_documento (id, version, vehiculo_id, clase) VALUES (gen_random_uuid(), 1, '33333333-3333-3333-3333-333333333333', 'poliza')`,
		"svc_catalogos debe poder insertar un documento de vehículo")

	// Contrato y SLA (0008, E5-T4): mismo patrón de versionado por vigencia (P8).
	// El INSERT omite `estado` (0008 lo relajó a NULL): el schema del contrato no
	// lo expone. `descripcion` es la columna que 0008 agregó.
	contratoID := "66666666-6666-6666-6666-666666666666"
	mustExec(t, ctx, pool,
		fmt.Sprintf(`INSERT INTO catalogos.contrato (id, version, cliente_id, descripcion) VALUES ('%s', 1, '%s', 'marco')`, contratoID, clienteID),
		"svc_catalogos debe poder insertar una versión de contrato")
	mustExec(t, ctx, pool,
		fmt.Sprintf(`UPDATE catalogos.contrato SET vigente_hasta = now() WHERE id = '%s' AND version = 1`, contratoID),
		"svc_catalogos debe poder cerrar la vigencia de un contrato")
	slaID := "77777777-7777-7777-7777-777777777777"
	mustExec(t, ctx, pool,
		fmt.Sprintf(`INSERT INTO catalogos.sla (id, version, contrato_id, descripcion) VALUES ('%s', 1, '%s', 'respuesta en 30 min')`, slaID, contratoID),
		"svc_catalogos debe poder insertar una versión de SLA")
	mustExec(t, ctx, pool,
		fmt.Sprintf(`UPDATE catalogos.sla SET vigente_hasta = now() WHERE id = '%s' AND version = 1`, slaID),
		"svc_catalogos debe poder cerrar la vigencia de un SLA")

	// Valor de catálogo de tipo (0006/0007): mismo patrón de versionado (P8).
	valorID := "55555555-5555-5555-5555-555555555555"
	mustExec(t, ctx, pool,
		fmt.Sprintf(`INSERT INTO catalogos.valor_catalogo (id, version, tipo, codigo, etiqueta, estado) VALUES ('%s', 1, 'lineas_transporte', 'TRANSPORTES-SA', 'Transportes S.A.', 'activo')`, valorID),
		"svc_catalogos debe poder insertar un valor de catálogo de tipo")
	mustExec(t, ctx, pool,
		fmt.Sprintf(`UPDATE catalogos.valor_catalogo SET vigente_hasta = now() WHERE id = '%s' AND version = 1`, valorID),
		"svc_catalogos debe poder cerrar la vigencia de un valor de catálogo")

	// GPS (0009/0010, DEC-104 #5): solo lectura en V1.
	mustExec(t, ctx, pool, `SELECT 1 FROM catalogos.gps`, "svc_catalogos debe poder leer el catálogo de GPS")

	// Umbral de frescura (0013/0014): fila única, se lee y se reemplaza en sitio.
	mustExec(t, ctx, pool, `SELECT umbral_segundos FROM catalogos.umbral_frescura`,
		"svc_catalogos debe poder leer el umbral de frescura")
	mustExec(t, ctx, pool, `UPDATE catalogos.umbral_frescura SET umbral_segundos = 600, version = version + 1, actualizado_en = now()`,
		"svc_catalogos debe poder reemplazar el umbral de frescura")

	// Tiempo de alerta de pérdida de señal (0017/0018): misma forma que el de frescura.
	mustExec(t, ctx, pool, `UPDATE catalogos.umbral_alerta_sin_senal SET umbral_segundos = 90, version = version + 1, actualizado_en = now()`,
		"svc_catalogos debe poder reemplazar el tiempo de alerta")

	// Enlace de Motive (0015/0016, E2-T12): una vigencia nueva es un INSERT y
	// cerrarla es un UPDATE solo de vigente_hasta y causa_cierre (P8).
	enlaceID := "88888888-8888-8888-8888-888888888888"
	mustExec(t, ctx, pool,
		fmt.Sprintf(`INSERT INTO catalogos.enlace_motive (enlace_id, vehicle_id, vehiculo_id, causa) VALUES ('%s', 'M-1', '%s', 'alta')`, enlaceID, vehiculoID),
		"svc_catalogos debe poder abrir una vigencia del enlace de Motive")
	mustExec(t, ctx, pool,
		fmt.Sprintf(`UPDATE catalogos.enlace_motive SET vigente_hasta = now() + interval '1 second', causa_cierre = 'quitado' WHERE enlace_id = '%s'`, enlaceID),
		"svc_catalogos debe poder cerrar una vigencia del enlace de Motive")

	// Publicar catalogo.actualizado con el publicador real, en una tx.
	inTx(t, ctx, pool, "svc_catalogos debe poder publicar en su outbox", func(tx pgx.Tx) error {
		return outbox.NewPublisher().Publish(ctx, tx, outbox.Event{
			Tipo: "catalogo.actualizado", AgregadoID: clienteID, Payload: map[string]any{},
		})
	})
	// El relay marca la fila publicada con esta sentencia (platform-go/outbox).
	mustExec(t, ctx, pool,
		`UPDATE outbox SET publicado = true, publicado_en = now() WHERE id = (SELECT min(id) FROM outbox)`,
		"svc_catalogos debe poder marcar el outbox como publicado")

	// Registrar un sesion.revocada consumido, con el inbox real.
	inTx(t, ctx, pool, "svc_catalogos debe poder registrar en su inbox", func(tx pgx.Tx) error {
		return inbox.Registrar(ctx, tx, "22222222-2222-2222-2222-222222222222", "sesion.revocada", "catalogos")
	})

	// --- Lo que el caso de uso NO necesita: la base lo rechaza. ---
	denied := []struct{ sql, wantErr, msg string }{
		{`DELETE FROM catalogos.cliente`, "permission denied for table cliente",
			"no se borra en firme una versión (P8)"},
		{`UPDATE catalogos.cliente SET nombre = 'otro'`, "permission denied for table cliente",
			"no se reescribe una versión: solo se cierra su vigencia (P8)"},
		{`UPDATE catalogos.cliente SET correo = 'otro@x'`, "permission denied for table cliente",
			"el contacto de 0012 tampoco se reescribe en una versión (P8)"},
		{`DELETE FROM catalogos.contrato`, "permission denied for table contrato", "no se borra un contrato"},
		{`DELETE FROM catalogos.sla`, "permission denied for table sla", "no se borra un SLA"},
		{`DELETE FROM catalogos.custodio`, "permission denied for table custodio", "no se borra un custodio"},
		{`UPDATE catalogos.custodio SET nombre = 'otro'`, "permission denied for table custodio",
			"no se reescribe una versión de custodio: solo se cierra su vigencia (P8)"},
		{`DELETE FROM catalogos.vehiculo`, "permission denied for table vehiculo",
			"no se borra en firme una versión de vehículo (P8)"},
		{`UPDATE catalogos.vehiculo SET placas = 'x'`, "permission denied for table vehiculo",
			"no se reescribe una versión de vehículo: solo se cierra su vigencia (P8)"},
		{`DELETE FROM catalogos.vehiculo_documento`, "permission denied for table vehiculo_documento",
			"no se borra en firme un documento de vehículo (P8)"},
		{`UPDATE catalogos.vehiculo_documento SET clase = 'x'`, "permission denied for table vehiculo_documento",
			"no se reescribe un documento: solo se cierra su vigencia (P8)"},
		{`DELETE FROM catalogos.valor_catalogo`, "permission denied for table valor_catalogo",
			"no se borra en firme un valor de catálogo (P8)"},
		{`UPDATE catalogos.valor_catalogo SET etiqueta = 'otra'`, "permission denied for table valor_catalogo",
			"no se reescribe una versión de valor: solo se cierra su vigencia (P8)"},
		{`DELETE FROM catalogos.enlace_motive`, "permission denied for table enlace_motive",
			"no se borra en firme una vigencia del enlace (P8)"},
		{`UPDATE catalogos.enlace_motive SET vehicle_id = 'otro'`, "permission denied for table enlace_motive",
			"no se reescribe una vigencia del enlace: solo se cierra (P8)"},
		{`UPDATE catalogos.enlace_motive SET vigente_desde = now()`, "permission denied for table enlace_motive",
			"el inicio de una vigencia no se reescribe"},
		{`DELETE FROM catalogos.umbral_frescura`, "permission denied for table umbral_frescura",
			"el umbral de frescura no se borra"},
		{`DELETE FROM catalogos.umbral_alerta_sin_senal`, "permission denied for table umbral_alerta_sin_senal",
			"el tiempo de alerta no se borra"},
		{`DELETE FROM catalogos.outbox`, "permission denied for table outbox", "no se borra el outbox"},
		{`INSERT INTO catalogos.gps (id, identificador) VALUES (gen_random_uuid(), 'x')`, "permission denied for table gps",
			"el catálogo de GPS es de solo lectura en V1"},
		{`UPDATE catalogos.gps SET activo = false`, "permission denied for table gps",
			"el catálogo de GPS es de solo lectura en V1"},
		{`UPDATE catalogos.inbox_evento SET tipo = 'x'`, "permission denied for table inbox_evento",
			"el inbox no se reescribe"},
		{`DELETE FROM catalogos.inbox_evento`, "permission denied for table inbox_evento", "el inbox no se borra"},
		{`SELECT 1 FROM catalogos.tabla_futura`, "permission denied for table tabla_futura",
			"una tabla futura no hereda privilegios por defecto"},
		{fmt.Sprintf(`SELECT 1 FROM %s.dato`, foreignSchema), "permission denied for schema " + foreignSchema,
			"svc_catalogos no alcanza el esquema de otro módulo (I1)"},
	}
	for _, d := range denied {
		mustDeny(t, ctx, pool, d.sql, d.wantErr, d.msg)
	}

	// --- Ningún otro rol alcanza catalogos: no hay GRANT a PUBLIC ni a terceros. ---
	foreignPool, closeForeign := dbtest.PoolAs(t, ctx, foreignRole, "")
	defer closeForeign()
	mustDeny(t, ctx, foreignPool, `SELECT 1 FROM catalogos.cliente`, "permission denied for schema catalogos",
		"un rol ajeno no alcanza el esquema catalogos (I1)")

	// --- svc_catalogos tiene USAGE sobre un solo esquema de módulo: el suyo. ---
	assertUsageOnlyOn(t, ctx, admin, role, schema)
}

// applyMigrations aplica, como admin, todos los .sql del esquema en orden de
// nombre: 0001 (estructura) y luego 0002 (grants).
func applyMigrations(t *testing.T, ctx context.Context, admin *pgx.Conn) {
	t.Helper()
	files, err := fs.Glob(migrations.FS, schema+"/*.sql")
	if err != nil {
		t.Fatalf("listar migraciones: %v", err)
	}
	sort.Strings(files)
	if len(files) < 2 {
		t.Fatalf("se esperaban al menos 0001 y 0002, hay: %v", files)
	}
	for _, f := range files {
		sql, err := migrations.FS.ReadFile(f)
		if err != nil {
			t.Fatalf("leer %s: %v", f, err)
		}
		if _, err := admin.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("aplicar %s: %v", f, err)
		}
	}
}

// assertUsageOnlyOn afirma que el rol tiene USAGE solo sobre wantSchema entre
// los esquemas no de sistema. Se excluye `public`: su USAGE llega por el
// pseudo-rol PUBLIC (default de Postgres), es política de la base y no del
// módulo; queda como pregunta abierta de E0-T5.
func assertUsageOnlyOn(t *testing.T, ctx context.Context, admin *pgx.Conn, roleName, wantSchema string) {
	t.Helper()
	rows, err := admin.Query(ctx, `
		SELECT n.nspname FROM pg_namespace n
		 WHERE has_schema_privilege($1, n.oid, 'USAGE')
		   AND n.nspname NOT LIKE 'pg\_%' AND n.nspname <> 'information_schema'
		   AND n.nspname <> 'public'
		 ORDER BY 1`, roleName)
	if err != nil {
		t.Fatalf("consultar USAGE de %s: %v", roleName, err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("leer USAGE de %s: %v", roleName, err)
	}
	if len(got) != 1 || got[0] != wantSchema {
		t.Fatalf("%s debe tener USAGE solo sobre [%s], tiene: %v", roleName, wantSchema, got)
	}
}

func inTx(t *testing.T, ctx context.Context, pool *pgxpool.Pool, msg string, fn func(pgx.Tx) error) {
	t.Helper()
	if err := pgx.BeginFunc(ctx, pool, fn); err != nil {
		t.Fatalf("%s: %v", msg, err)
	}
}

func mustExec(t *testing.T, ctx context.Context, pool *pgxpool.Pool, sql, msg string) {
	t.Helper()
	if _, err := pool.Exec(ctx, sql); err != nil {
		t.Fatalf("%s: %v", msg, err)
	}
}

func mustDeny(t *testing.T, ctx context.Context, pool *pgxpool.Pool, sql, wantErr, msg string) {
	t.Helper()
	_, err := pool.Exec(ctx, sql)
	if err == nil {
		t.Fatalf("%s: la operación tuvo éxito pero debía ser denegada", msg)
	}
	if !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("%s: se esperaba un error con %q, se obtuvo: %v", msg, wantErr, err)
	}
}

// TestMigracionesReaplicables: aplicar el módulo completo dos veces con
// migrate.Aplicar (v0.1.9 aquí; core, con v0.1.13, lo hace en cada arranque) no falla, no duplica ni
// pierde datos, y deja los grants de TODAS las tablas, incluida enlace_motive:
// 0002 revoca todo y los archivos de grants posteriores lo vuelven a otorgar.
func TestMigracionesReaplicables(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	admin, closeAdmin := dbtest.AdminConn(t, ctx)
	defer closeAdmin()
	cleanup := func() {
		dbtest.Exec(t, ctx, admin, "DROP SCHEMA IF EXISTS catalogos CASCADE")
		dbtest.Exec(t, ctx, admin, "DROP ROLE IF EXISTS svc_catalogos")
	}
	cleanup()
	defer cleanup()

	modulo := migrate.Modulo{Nombre: "catalogos", Esquemas: []migrate.Esquema{
		{Nombre: schema, Rol: role, FS: migrations.FS, Dir: schema},
	}}
	aplicar := func() {
		t.Helper()
		// Abrimos la tx a mano y la pasamos como Ejecutor: esto NO ejercita la
		// transacción única, el advisory lock ni el lock_timeout de migrate.Aplicar
		// de platform-go v0.1.13 (este repo fija v0.1.9). Solo prueba que 0002 +
		// los grants posteriores son reaplicables dentro de una tx. En producción
		// manda el pin de core (v0.1.13).
		err := pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error {
			return migrate.Aplicar(ctx, modulo, func(string) (migrate.Ejecutor, error) { return tx, nil })
		})
		if err != nil {
			t.Fatalf("migrate.Aplicar: %v", err)
		}
	}
	aplicar()

	// Datos que la segunda pasada no debe tocar: una vigencia abierta del enlace y
	// el umbral de frescura fijado.
	vehiculoID, enlaceID := "33333333-3333-3333-3333-333333333333", "88888888-8888-8888-8888-888888888888"
	dbtest.Exec(t, ctx, admin, fmt.Sprintf(`INSERT INTO catalogos.vehiculo (id, version, tipo, estado, cliente_id) VALUES ('%s', 1, 'coche', 'activa', gen_random_uuid())`, vehiculoID))
	dbtest.Exec(t, ctx, admin, fmt.Sprintf(`INSERT INTO catalogos.enlace_motive (enlace_id, vehicle_id, vehiculo_id, causa) VALUES ('%s', 'M-1', '%s', 'alta')`, enlaceID, vehiculoID))
	dbtest.Exec(t, ctx, admin, `UPDATE catalogos.umbral_frescura SET umbral_segundos = 777`)

	aplicar() // segunda pasada: el estado de arranque normal

	var filas, umbral int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM catalogos.enlace_motive WHERE enlace_id = $1 AND vigente_hasta IS NULL`, enlaceID).Scan(&filas); err != nil || filas != 1 {
		t.Fatalf("la vigencia del enlace tras reaplicar: %d filas (%v); quiere 1 intacta", filas, err)
	}
	if err := admin.QueryRow(ctx, `SELECT umbral_segundos FROM catalogos.umbral_frescura`).Scan(&umbral); err != nil || umbral != 777 {
		t.Fatalf("umbral tras reaplicar = %d (%v); quiere 777", umbral, err)
	}

	// Los grants sobreviven a la segunda pasada, tabla por tabla.
	pool, closePool := dbtest.PoolAs(t, ctx, role, schema)
	defer closePool()
	for _, tabla := range []string{"cliente", "contrato", "sla", "custodio", "vehiculo", "vehiculo_documento", "valor_catalogo", "gps", "umbral_frescura", "umbral_alerta_sin_senal", "enlace_motive", "outbox", "inbox_evento"} {
		mustExec(t, ctx, pool, "SELECT 1 FROM catalogos."+tabla+" LIMIT 1", "svc_catalogos debe leer "+tabla+" tras reaplicar")
	}
	mustExec(t, ctx, pool,
		fmt.Sprintf(`UPDATE catalogos.enlace_motive SET vigente_hasta = now() + interval '1 second', causa_cierre = 'quitado' WHERE enlace_id = '%s'`, enlaceID),
		"svc_catalogos debe poder cerrar la vigencia tras reaplicar")
	mustExec(t, ctx, pool,
		`INSERT INTO catalogos.enlace_motive (enlace_id, vehicle_id, vehiculo_id, causa) VALUES (gen_random_uuid(), 'M-2', '33333333-3333-3333-3333-333333333333', 'alta')`,
		"svc_catalogos debe poder abrir una vigencia tras reaplicar")
	mustDeny(t, ctx, pool, `DELETE FROM catalogos.enlace_motive`, "permission denied for table enlace_motive", "sigue sin poder borrar tras reaplicar")
	mustDeny(t, ctx, pool, `UPDATE catalogos.enlace_motive SET vehicle_id = 'x'`, "permission denied for table enlace_motive", "sigue sin poder reescribir tras reaplicar")
}
