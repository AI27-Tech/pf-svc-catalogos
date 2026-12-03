package catalogos_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"sort"
	"sync"
	"testing"
	"time"

	catclient "github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/catalogos"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/dbtest"
	"github.com/AI27-Tech/pf-svc-catalogos/migrations"
)

// Pruebas del umbral de frescura de la posición GPS (tracer.52, DEC-159
// #16.12): semilla de 300 s, PUT con validación, evento en la outbox e
// idempotencia de la migración. Van por HTTP y por fachada, contra Postgres.

const rutaUmbral = "/api/v1/parametros/frescura-posicion"

func decodificarUmbral(t *testing.T, cuerpo string) catclient.UmbralFrescura {
	t.Helper()
	var u catclient.UmbralFrescura
	if err := json.Unmarshal([]byte(cuerpo), &u); err != nil {
		t.Fatalf("decodificar %q: %v", cuerpo, err)
	}
	return u
}

func TestUmbralFrescura(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m := moduloConCatalogos(t, ctx)
	admin, closeAdmin := dbtest.AdminConn(t, ctx)
	defer closeAdmin()
	mux := http.NewServeMux()
	m.Routes(mux)

	eventos := func() (n, version int) {
		err := admin.QueryRow(ctx, `
			SELECT count(*), coalesce(max(version), 0) FROM catalogos.outbox
			 WHERE tipo = 'catalogo.actualizado' AND agregado_id = 'frescura-posicion'
			   AND payload->>'entidad' = 'parametro' AND payload->>'entidad_id' = 'frescura-posicion'`).
			Scan(&n, &version)
		if err != nil {
			t.Fatalf("contar eventos: %v", err)
		}
		return n, version
	}

	// Semilla: 300 s con marca de actualización, sin evento.
	status, cuerpo := pedir(t, mux, http.MethodGet, rutaUmbral, "")
	if u := decodificarUmbral(t, cuerpo); status != http.StatusOK || u.UmbralSegundos != 300 || u.ActualizadoEn == nil {
		t.Fatalf("GET inicial: %d %s; quiere 200 con 300 y actualizado_en", status, cuerpo)
	}
	if n, _ := eventos(); n != 0 {
		t.Fatalf("la semilla no debe emitir evento; hay %d", n)
	}

	// PUT válido: devuelve el valor nuevo, lo guarda y emite el evento.
	status, cuerpo = pedir(t, mux, http.MethodPut, rutaUmbral, `{"umbral_segundos":600}`)
	if u := decodificarUmbral(t, cuerpo); status != http.StatusOK || u.UmbralSegundos != 600 {
		t.Fatalf("PUT 600: %d %s; quiere 200 con 600", status, cuerpo)
	}
	if _, cuerpo = pedir(t, mux, http.MethodGet, rutaUmbral, ""); decodificarUmbral(t, cuerpo).UmbralSegundos != 600 {
		t.Fatalf("GET tras PUT: %s; quiere 600", cuerpo)
	}
	if n, v := eventos(); n != 1 || v != 2 {
		t.Fatalf("tras el PUT: %d eventos (versión %d); quiere 1 de versión 2", n, v)
	}

	// Inválidos: 400 y nada cambia (ni valor ni eventos). 1 es el mínimo válido.
	for _, c := range []string{`{"umbral_segundos":0}`, `{"umbral_segundos":-5}`, `{}`, `{"umbral_segundos":1.5}`, `{"umbral_segundos":2147483648}`, `{"umbral_segundos":"10"}`, `no json`} {
		if status, cuerpo := pedir(t, mux, http.MethodPut, rutaUmbral, c); status != http.StatusBadRequest {
			t.Errorf("PUT %s: %d %s; quiere 400", c, status, cuerpo)
		}
	}
	if n, _ := eventos(); n != 1 {
		t.Fatalf("los PUT inválidos no emiten evento; hay %d", n)
	}
	if _, cuerpo := pedir(t, mux, http.MethodGet, rutaUmbral, ""); decodificarUmbral(t, cuerpo).UmbralSegundos != 600 {
		t.Fatalf("tras PUT inválidos el valor cambió: %s; quiere 600", cuerpo)
	}
	if status, _ := pedir(t, mux, http.MethodPut, rutaUmbral, `{"umbral_segundos":1}`); status != http.StatusOK {
		t.Fatalf("PUT 1: %d; quiere 200 (mínimo válido)", status)
	}

	// Dos PUT concurrentes se serializan: versiones consecutivas, sin huecos ni repetidas.
	_, vAntes := eventos()
	var wg sync.WaitGroup
	for _, n := range []int{700, 800} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if status, cuerpo := pedir(t, mux, http.MethodPut, rutaUmbral, fmt.Sprintf(`{"umbral_segundos":%d}`, n)); status != http.StatusOK {
				t.Errorf("PUT concurrente %d: %d %s", n, status, cuerpo)
			}
		}()
	}
	wg.Wait()
	rows, err := admin.Query(ctx, `
		SELECT version FROM catalogos.outbox
		 WHERE tipo = 'catalogo.actualizado' AND payload->>'entidad' = 'parametro'
		   AND payload->>'entidad_id' = 'frescura-posicion' AND version > $1 ORDER BY version`, vAntes)
	if err != nil {
		t.Fatalf("leer versiones: %v", err)
	}
	var vs []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan versión: %v", err)
		}
		vs = append(vs, v)
	}
	rows.Close()
	if len(vs) != 2 || vs[0] != vAntes+1 || vs[1] != vAntes+2 {
		t.Fatalf("versiones concurrentes %v; quiere [%d %d]", vs, vAntes+1, vAntes+2)
	}
	// Restaura 1 para que la fachada y la idempotencia sigan viendo el valor esperado.
	if status, _ := pedir(t, mux, http.MethodPut, rutaUmbral, `{"umbral_segundos":1}`); status != http.StatusOK {
		t.Fatalf("restaurar a 1: %d", status)
	}

	// Fachada en proceso: misma semántica (I3).
	u, err := m.Consultas().ObtenerUmbralFrescura(ctx)
	if err != nil || u.UmbralSegundos != 1 {
		t.Fatalf("fachada Obtener: %+v %v; quiere 1", u, err)
	}
	if _, err := m.Comandos().FijarUmbralFrescura(ctx, catclient.UmbralFrescuraEntrada{UmbralSegundos: 0}); err == nil {
		t.Fatal("fachada Fijar(0) debe fallar con validación")
	}

	// Idempotencia: reaplicar 0013 y 0014 no pisa el valor fijado ni duplica fila.
	files, _ := fs.Glob(migrations.FS, "catalogos/001[34]_*.sql")
	sort.Strings(files)
	if len(files) != 2 {
		t.Fatalf("migraciones 0013/0014: %v", files)
	}
	for range 2 {
		for _, f := range files {
			b, err := migrations.FS.ReadFile(f)
			if err != nil {
				t.Fatalf("leer %s: %v", f, err)
			}
			dbtest.Exec(t, ctx, admin, string(b))
		}
	}
	var valor, filas int
	if err := admin.QueryRow(ctx, `SELECT min(umbral_segundos), count(*) FROM catalogos.umbral_frescura`).Scan(&valor, &filas); err != nil || valor != 1 || filas != 1 {
		t.Fatalf("tras reaplicar: valor %d filas %d err %v; quiere 1 y 1 fila", valor, filas, err)
	}
}
