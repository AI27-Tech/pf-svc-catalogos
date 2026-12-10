// Package catalogos es el registro maestro de las entidades sobre las que la
// operación trabaja: clientes, contratos, SLA, vehículos de AI27 (coche/moto),
// custodios y catálogos de tipo. Es una HOJA del grafo (catalogo -> []): no
// llama a operacion ni a ningún módulo de dominio. Su única arista saliente es
// la restringida a identidad para revocación de sesión (DEC-051/058).
//
// Frontera (ADR 31): catalogos es dueño de los ÁTOMOS (vehículo, custodio);
// NO de la `unidad` (paquete vehículo + custodios), su roster, disponibilidad
// ni reserva, que son de operacion. catalogos responde "qué es y si es apto";
// operacion responde "si está libre y la toma". No existe aquí una bandera
// `disponible`, y en V1 la APTITUD ES INFORMATIVA: no gatea nada (DEC-055).
//
// Este archivo es la superficie pública del módulo (00 "Forma de un módulo").
// Scaffolding inicial: el cableado existe, la lógica de negocio real no.
package catalogos

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	catclient "github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/catalogos"
	"github.com/AI27-Tech/pf-pkg-platform-go/bus"
	platformerrors "github.com/AI27-Tech/pf-pkg-platform-go/errors"
	"github.com/AI27-Tech/pf-pkg-platform-go/outbox"
	"github.com/AI27-Tech/pf-pkg-platform-go/pgxpool"
	"github.com/AI27-Tech/pf-pkg-platform-go/worker"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/clientes"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/custodios"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/enlaces"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/gps"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/parametros"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/sla"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/tipos"
	"github.com/AI27-Tech/pf-svc-catalogos/internal/vehiculos"
	"github.com/google/uuid"
)

// Pools agrupa los pools por rol que el módulo necesita. catalogos usa un solo
// esquema y un solo rol (`svc_catalogos`), así que recibe un único pool
// (00 regla 4). No comparte pool entre roles.
type Pools struct {
	Catalogos *pgxpool.Pool
}

// Deps agrupa los puertos de salida que la raíz resuelve por el consumidor.
// catalogos es hoja: su único puerto es la revocación de sesión (restringida a
// identidad, DEC-051). Se deja como dependencia opcional para no bloquear el
// esqueleto; su cableado real llega con el consumidor de sesion.revocada.
type Deps struct {
	// Revocacion consulta la lista de sesiones revocadas al arrancar y una
	// sesión puntual en modo degradado (ADR 26 §4–§5). Puede ser nil en el
	// esqueleto; entonces la autorización corre sin proyección de tombstones.
	Revocacion RevocacionPort
	// BusPublisher es el publicador del bus por el que el relay drena
	// catalogos.outbox (catalogo.actualizado, ADR 29). Con nil no hay relay
	// (arranque standalone sin bus) y los avisos se quedan en la tabla.
	BusPublisher bus.Publisher
}

// RevocacionPort es la arista restringida a identidad (solo dos operaciones,
// DEC-051). La declara el consumidor (este módulo); la raíz la implementa con
// el adaptador en proceso (dentro de core) o HTTP. Scaffolding: la interfaz
// existe, no hay implementación cableada aquí.
type RevocacionPort interface {
	// ListarRevocadas devuelve las sesiones revocadas para el snapshot inicial.
	ListarRevocadas(ctx context.Context) ([]string, error)
	// ObtenerSesion consulta una sesión puntual en modo degradado.
	ObtenerSesion(ctx context.Context, sesionID string) (revocada bool, err error)
}

// PresupuestoRevocacion es el presupuesto de tiempo de la arista restringida a
// identidad (RevocacionPort). Se exporta JUNTO AL PUERTO por la obligación I3
// (ADR 17): el adaptador HTTP de este repo y el EN PROCESO de pf-svc-core deben
// usar EXACTAMENTE el mismo valor; core lo lee de aquí y no duplica el número.
//
// Es el presupuesto de UNA llamada puntual (snapshot al arrancar o fallback
// ObtenerSesion), no el umbral de frescura del canal: ese umbral (15 s sin
// frescura antes del fallback, 30 s de corte máximo) lo fija ADR 26 y es
// independiente del timeout de una sola llamada HTTP. El valor concreto no está
// en las fuentes; 2 s es el default común, y no es un número de negocio aprobado.
const PresupuestoRevocacion = 2 * time.Second

// Module es la instancia del módulo catalogos ya construida.
type Module struct {
	pools Pools
	deps  Deps
	// Casos de uso por sub-módulo. Se van agregando conforme se implementan.
	vehiculos  *vehiculos.Repositorio
	custodios  *custodios.Repositorio
	tipos      *tipos.Repositorio
	contratos  *clientes.RepositorioContrato
	clientes   *clientes.RepositorioCliente
	sla        *sla.Repositorio
	gps        *gps.Repositorio
	parametros *parametros.Repositorio
	enlaces    *enlaces.Repositorio
	relay      worker.Worker // nil sin BusPublisher
	// republicador siembra el estado inicial de enlace_motive.cambiado al
	// arrancar; nil sin BusPublisher (sin bus no hay quien consuma).
	republicador worker.Worker
	// republicadorParametros siembra parametro.cambiado al arrancar (E2-T14).
	republicadorParametros worker.Worker
}

// New construye el módulo con sus pools y puertos ya resueltos. No lee entorno
// (00 regla 4): la raíz le pasa todo construido.
func New(p Pools, d Deps) (*Module, error) {
	var relay, republicador, republicadorParametros worker.Worker
	repEnlaces := enlaces.NewRepositorio(p.Catalogos)
	repParametros := parametros.NewRepositorio(p.Catalogos)
	if d.BusPublisher != nil {
		relay = outbox.NewRelay("outbox-relay:catalogos", p.Catalogos, d.BusPublisher, outbox.RelayOpciones{})
		republicador = enlaces.NewRepublicador(repEnlaces)
		republicadorParametros = enlaces.NewRepublicadorDe("republicar-parametros:catalogos", repParametros.Republicar)
	}
	return &Module{
		relay:                  relay,
		republicador:           republicador,
		republicadorParametros: republicadorParametros,
		enlaces:                repEnlaces,
		pools:                  p,
		deps:                   d,
		vehiculos:              vehiculos.NewRepositorio(p.Catalogos),
		custodios:              custodios.NewRepositorio(p.Catalogos),
		tipos:                  tipos.NewRepositorio(p.Catalogos),
		contratos:              clientes.NewRepositorioContrato(p.Catalogos),
		clientes:               clientes.NewRepositorioCliente(p.Catalogos),
		sla:                    sla.NewRepositorio(p.Catalogos),
		gps:                    gps.NewRepositorio(p.Catalogos),
		parametros:             repParametros,
	}, nil
}

// Routes monta las rutas HTTP del módulo bajo /api/v1/... en el mux dado. Solo
// monta las operaciones presentes en la versión fijada de catalogos.yaml
// (contrato primero, 00 regla 6). Hoy monta vehículos (E5-T1), custodios
// (E5-T2), catálogos de tipo (E5-T3) y contratos/SLA (E5-T4), todas cerradas en
// tracer.8. También monta el listado de clientes (selector, E8-T11), la lectura
// de un cliente por id (detalle de emergencia de Reacción) y el alta y la edición
// de la organización cliente (E8-T19, tracer.40).
func (m *Module) Routes(mux *http.ServeMux) {
	// Vehículos (superficie completa de E5-T1 sobre tracer.6). Los handlers
	// delegan en los MISMOS casos de uso que Consultas()/Comandos() (I3): el
	// adaptador HTTP y el en-proceso no divergen.
	q := m.Consultas()
	cmd := m.Comandos()

	// GET /api/v1/vehiculos — listado paginado, o lote si viene ?ids (C4).
	// `ids` y `cursor` son mutuamente excluyentes (contrato); con ambos, 400.
	mux.HandleFunc("GET /api/v1/vehiculos", func(w http.ResponseWriter, r *http.Request) {
		idsRaw := r.URL.Query().Get("ids")
		cursorRaw := r.URL.Query().Get("cursor")
		if idsRaw != "" && cursorRaw != "" {
			escribirError(w, platformerrors.NewValidacion("ids y cursor son mutuamente excluyentes"))
			return
		}
		if idsRaw != "" {
			ids, err := parsearIDs(idsRaw)
			if err != nil {
				escribirError(w, err)
				return
			}
			pag, err := q.ListarVehiculosPorLote(r.Context(), ids)
			if err != nil {
				escribirError(w, err)
				return
			}
			escribirJSON(w, http.StatusOK, pag)
			return
		}
		var cursor *catclient.Cursor
		if cursorRaw != "" {
			cursor = &cursorRaw
		}
		pag, err := q.ListarVehiculos(r.Context(), cursor)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, pag)
	})

	// POST /api/v1/vehiculos — alta.
	mux.HandleFunc("POST /api/v1/vehiculos", func(w http.ResponseWriter, r *http.Request) {
		var entrada catclient.VehiculoEntrada
		if err := json.NewDecoder(r.Body).Decode(&entrada); err != nil {
			escribirError(w, platformerrors.NewValidacion("cuerpo inválido"))
			return
		}
		v, err := cmd.CrearVehiculo(r.Context(), entrada)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusCreated, v)
	})

	// GET /api/v1/vehiculos/{id} — vigente, o ?a_fecha (C9).
	mux.HandleFunc("GET /api/v1/vehiculos/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de vehículo inválido"))
			return
		}
		aFecha, err := parsearAFecha(r.URL.Query().Get("a_fecha"))
		if err != nil {
			escribirError(w, err)
			return
		}
		v, err := q.ObtenerVehiculo(r.Context(), id, aFecha)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, v)
	})

	// PATCH /api/v1/vehiculos/{id} — nueva versión.
	mux.HandleFunc("PATCH /api/v1/vehiculos/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de vehículo inválido"))
			return
		}
		var cambios catclient.VehiculoCambios
		if err := json.NewDecoder(r.Body).Decode(&cambios); err != nil {
			escribirError(w, platformerrors.NewValidacion("cuerpo inválido"))
			return
		}
		v, err := cmd.ActualizarVehiculo(r.Context(), id, cambios)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, v)
	})

	// GET /api/v1/vehiculos/{id}/aptitud — aptitud informativa.
	mux.HandleFunc("GET /api/v1/vehiculos/{id}/aptitud", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de vehículo inválido"))
			return
		}
		clienteRaw := r.URL.Query().Get("cliente_id")
		if clienteRaw == "" {
			escribirError(w, platformerrors.NewValidacion("cliente_id es obligatorio"))
			return
		}
		clienteID, err := uuid.Parse(clienteRaw)
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("cliente_id inválido"))
			return
		}
		ap, err := q.AptitudVehiculo(r.Context(), id, clienteID)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, ap)
	})

	// --- Clientes. GET /api/v1/clientes: sin `ids`, el selector para crear un
	// viaje por Operación (E8-T11), paginado por cursor y solo clientes activos
	// (DEC-101 #1); con `ids`, la lectura por lote (C4, consumidores bff y
	// mensajeria), mismo código que vehículos: `ids` y `cursor` son mutuamente
	// excluyentes (400). El alcance del jefe_operativo lo aplican bff/operacion
	// (DEC-101 #2), no catalogos.
	mux.HandleFunc("GET /api/v1/clientes", func(w http.ResponseWriter, r *http.Request) {
		idsRaw := r.URL.Query().Get("ids")
		cursorRaw := r.URL.Query().Get("cursor")
		if idsRaw != "" && cursorRaw != "" {
			escribirError(w, platformerrors.NewValidacion("ids y cursor son mutuamente excluyentes"))
			return
		}
		if idsRaw != "" {
			ids, err := parsearIDs(idsRaw)
			if err != nil {
				escribirError(w, err)
				return
			}
			pag, err := q.ListarClientesPorLote(r.Context(), ids)
			if err != nil {
				escribirError(w, err)
				return
			}
			escribirJSON(w, http.StatusOK, pag)
			return
		}
		var cursor *catclient.Cursor
		if cursorRaw != "" {
			cursor = &cursorRaw
		}
		pag, err := q.ListarClientes(r.Context(), cursor)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, pag)
	})

	// GET /api/v1/clientes/{id} — versión vigente, activo o inactivo (detalle de
	// emergencia de Reacción vía el adaptador HTTP del bff).
	mux.HandleFunc("GET /api/v1/clientes/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de cliente inválido"))
			return
		}
		cl, err := q.ObtenerCliente(r.Context(), id)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, cl)
	})

	// PUT /api/v1/clientes/{id} — alta idempotente por id (tracer.40, DEC-144 #2):
	// 201 si se creó, 200 si ya existía (sin modificarlo).
	mux.HandleFunc("PUT /api/v1/clientes/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de cliente inválido"))
			return
		}
		var entrada catclient.ClienteEntrada
		if err := json.NewDecoder(r.Body).Decode(&entrada); err != nil {
			escribirError(w, platformerrors.NewValidacion("cuerpo inválido"))
			return
		}
		cl, creado, err := cmd.CrearCliente(r.Context(), id, entrada)
		if err != nil {
			escribirError(w, err)
			return
		}
		status := http.StatusOK
		if creado {
			status = http.StatusCreated
		}
		escribirJSON(w, status, cl)
	})

	// PATCH /api/v1/clientes/{id} — nueva versión (editar o desactivar).
	mux.HandleFunc("PATCH /api/v1/clientes/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de cliente inválido"))
			return
		}
		var cambios catclient.ClienteCambios
		if err := json.NewDecoder(r.Body).Decode(&cambios); err != nil {
			escribirError(w, platformerrors.NewValidacion("cuerpo inválido"))
			return
		}
		cl, err := cmd.ActualizarCliente(r.Context(), id, cambios)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, cl)
	})

	// --- GPS (selector de la ficha técnica, E8-T12 / DEC-104 #5). Solo lectura:
	// GET /api/v1/gps, paginado por cursor, solo dispositivos activos.
	mux.HandleFunc("GET /api/v1/gps", func(w http.ResponseWriter, r *http.Request) {
		var cursor *catclient.Cursor
		if cursorRaw := r.URL.Query().Get("cursor"); cursorRaw != "" {
			cursor = &cursorRaw
		}
		pag, err := q.ListarGps(r.Context(), cursor)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, pag)
	})

	// --- Custodios (superficie completa de E5-T2). Mismo patrón que vehículos:
	// los handlers delegan en los MISMOS casos de uso que Consultas()/Comandos()
	// (I3).

	// GET /api/v1/custodios — listado paginado, o lote si viene ?ids (C4).
	// `ids` y `cursor` son mutuamente excluyentes (contrato); con ambos, 400.
	mux.HandleFunc("GET /api/v1/custodios", func(w http.ResponseWriter, r *http.Request) {
		idsRaw := r.URL.Query().Get("ids")
		cursorRaw := r.URL.Query().Get("cursor")
		if idsRaw != "" && cursorRaw != "" {
			escribirError(w, platformerrors.NewValidacion("ids y cursor son mutuamente excluyentes"))
			return
		}
		if idsRaw != "" {
			ids, err := parsearIDs(idsRaw)
			if err != nil {
				escribirError(w, err)
				return
			}
			pag, err := q.ListarCustodiosPorLote(r.Context(), ids)
			if err != nil {
				escribirError(w, err)
				return
			}
			escribirJSON(w, http.StatusOK, pag)
			return
		}
		var cursor *catclient.Cursor
		if cursorRaw != "" {
			cursor = &cursorRaw
		}
		pag, err := q.ListarCustodios(r.Context(), cursor)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, pag)
	})

	// POST /api/v1/custodios — alta.
	mux.HandleFunc("POST /api/v1/custodios", func(w http.ResponseWriter, r *http.Request) {
		var entrada catclient.CustodioEntrada
		if err := json.NewDecoder(r.Body).Decode(&entrada); err != nil {
			escribirError(w, platformerrors.NewValidacion("cuerpo inválido"))
			return
		}
		cst, err := cmd.CrearCustodio(r.Context(), entrada)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusCreated, cst)
	})

	// GET /api/v1/custodios/{id} — vigente, o ?a_fecha (C9).
	mux.HandleFunc("GET /api/v1/custodios/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de custodio inválido"))
			return
		}
		aFecha, err := parsearAFecha(r.URL.Query().Get("a_fecha"))
		if err != nil {
			escribirError(w, err)
			return
		}
		cst, err := q.ObtenerCustodio(r.Context(), id, aFecha)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, cst)
	})

	// PATCH /api/v1/custodios/{id} — nueva versión.
	mux.HandleFunc("PATCH /api/v1/custodios/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de custodio inválido"))
			return
		}
		var cambios catclient.CustodioCambios
		if err := json.NewDecoder(r.Body).Decode(&cambios); err != nil {
			escribirError(w, platformerrors.NewValidacion("cuerpo inválido"))
			return
		}
		cst, err := cmd.ActualizarCustodio(r.Context(), id, cambios)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, cst)
	})

	// GET /api/v1/custodios/{id}/aptitud — aptitud informativa (DEC-055).
	mux.HandleFunc("GET /api/v1/custodios/{id}/aptitud", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de custodio inválido"))
			return
		}
		clienteRaw := r.URL.Query().Get("cliente_id")
		if clienteRaw == "" {
			escribirError(w, platformerrors.NewValidacion("cliente_id es obligatorio"))
			return
		}
		clienteID, err := uuid.Parse(clienteRaw)
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("cliente_id inválido"))
			return
		}
		ap, err := q.AptitudCustodio(r.Context(), id, clienteID)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, ap)
	})

	// --- Catálogos de tipo (E5-T3). UN solo recurso parametrizado por `{tipo}`
	// para las cinco listas de valores de V1 (contrato tracer.8, opción A). El
	// `{tipo}` se valida contra el enum TipoCatalogo; uno inválido es 400 (no
	// 404), porque es un valor de ruta mal formado, no un recurso ausente.

	// GET /api/v1/catalogos-tipo/{tipo} — lectura por lote (paginada por cursor).
	mux.HandleFunc("GET /api/v1/catalogos-tipo/{tipo}", func(w http.ResponseWriter, r *http.Request) {
		tipo := catclient.TipoCatalogo(r.PathValue("tipo"))
		var cursor *catclient.Cursor
		if cursorRaw := r.URL.Query().Get("cursor"); cursorRaw != "" {
			cursor = &cursorRaw
		}
		pag, err := q.ListarValoresCatalogo(r.Context(), tipo, cursor)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, pag)
	})

	// POST /api/v1/catalogos-tipo/{tipo} — alta de un valor (versión 1).
	mux.HandleFunc("POST /api/v1/catalogos-tipo/{tipo}", func(w http.ResponseWriter, r *http.Request) {
		tipo := catclient.TipoCatalogo(r.PathValue("tipo"))
		var entrada catclient.ValorCatalogoEntrada
		if err := json.NewDecoder(r.Body).Decode(&entrada); err != nil {
			escribirError(w, platformerrors.NewValidacion("cuerpo inválido"))
			return
		}
		v, err := cmd.CrearValorCatalogo(r.Context(), tipo, entrada)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusCreated, v)
	})

	// PATCH /api/v1/catalogos-tipo/{tipo}/{id} — nueva versión (modificar o
	// desactivar). Desactivar es enviar estado: inactivo por esta misma ruta.
	mux.HandleFunc("PATCH /api/v1/catalogos-tipo/{tipo}/{id}", func(w http.ResponseWriter, r *http.Request) {
		tipo := catclient.TipoCatalogo(r.PathValue("tipo"))
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de valor de catálogo inválido"))
			return
		}
		var cambios catclient.ValorCatalogoCambios
		if err := json.NewDecoder(r.Body).Decode(&cambios); err != nil {
			escribirError(w, platformerrors.NewValidacion("cuerpo inválido"))
			return
		}
		v, err := cmd.ActualizarValorCatalogo(r.Context(), tipo, id, cambios)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, v)
	})

	// --- Contratos y SLA (superficie completa de E5-T4 sobre tracer.8). Mismo
	// patrón de versionado que vehículos y custodios. INFORMATIVOS en V1 (DEC-022
	// #4 / DEC-025): la lectura `?a_fecha` sostiene la exportación probatoria (P8);
	// ningún flujo de E1 los consume para bloquear ni alertar. Los handlers
	// delegan en los MISMOS casos de uso que Consultas()/Comandos() (I3).

	// POST /api/v1/contratos — alta (crea la versión 1).
	mux.HandleFunc("POST /api/v1/contratos", func(w http.ResponseWriter, r *http.Request) {
		var entrada catclient.ContratoEntrada
		if err := json.NewDecoder(r.Body).Decode(&entrada); err != nil {
			escribirError(w, platformerrors.NewValidacion("cuerpo inválido"))
			return
		}
		ct, err := cmd.CrearContrato(r.Context(), entrada)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusCreated, ct)
	})

	// GET /api/v1/contratos/{id} — vigente, o ?a_fecha (lectura probatoria P8).
	mux.HandleFunc("GET /api/v1/contratos/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de contrato inválido"))
			return
		}
		aFecha, err := parsearAFecha(r.URL.Query().Get("a_fecha"))
		if err != nil {
			escribirError(w, err)
			return
		}
		ct, err := q.ObtenerContrato(r.Context(), id, aFecha)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, ct)
	})

	// PATCH /api/v1/contratos/{id} — nueva versión.
	mux.HandleFunc("PATCH /api/v1/contratos/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de contrato inválido"))
			return
		}
		var cambios catclient.ContratoCambios
		if err := json.NewDecoder(r.Body).Decode(&cambios); err != nil {
			escribirError(w, platformerrors.NewValidacion("cuerpo inválido"))
			return
		}
		ct, err := cmd.ActualizarContrato(r.Context(), id, cambios)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, ct)
	})

	// POST /api/v1/sla — alta (crea la versión 1).
	mux.HandleFunc("POST /api/v1/sla", func(w http.ResponseWriter, r *http.Request) {
		var entrada catclient.SlaEntrada
		if err := json.NewDecoder(r.Body).Decode(&entrada); err != nil {
			escribirError(w, platformerrors.NewValidacion("cuerpo inválido"))
			return
		}
		s, err := cmd.CrearSla(r.Context(), entrada)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusCreated, s)
	})

	// GET /api/v1/sla/{id} — vigente, o ?a_fecha (criterio de aceptación E5-T4).
	mux.HandleFunc("GET /api/v1/sla/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de sla inválido"))
			return
		}
		aFecha, err := parsearAFecha(r.URL.Query().Get("a_fecha"))
		if err != nil {
			escribirError(w, err)
			return
		}
		s, err := q.ObtenerSla(r.Context(), id, aFecha)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, s)
	})

	// PATCH /api/v1/sla/{id} — nueva versión.
	mux.HandleFunc("PATCH /api/v1/sla/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de sla inválido"))
			return
		}
		var cambios catclient.SlaCambios
		if err := json.NewDecoder(r.Body).Decode(&cambios); err != nil {
			escribirError(w, platformerrors.NewValidacion("cuerpo inválido"))
			return
		}
		s, err := cmd.ActualizarSla(r.Context(), id, cambios)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, s)
	})

	// --- Enlace de vehículos de Motive (E2-T12, DEC-163, tracer.53). La guarda
	// de rol (administrador, coordinador, jefe_operativo) la aplica el bff.
	mux.HandleFunc("GET /api/v1/vehiculos/{id}/enlace-motive", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de vehículo inválido"))
			return
		}
		e, err := q.ObtenerEnlaceMotiveVehiculo(r.Context(), id)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, e)
	})
	enlaceConCuerpo := func(exito int, op func(context.Context, catclient.Id, catclient.EnlaceMotiveEntrada) (*catclient.EnlaceMotive, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			id, err := uuid.Parse(r.PathValue("id"))
			if err != nil {
				escribirError(w, platformerrors.NewValidacion("id de vehículo inválido"))
				return
			}
			var entrada catclient.EnlaceMotiveEntrada
			if err := json.NewDecoder(r.Body).Decode(&entrada); err != nil {
				escribirError(w, platformerrors.NewValidacion("cuerpo inválido"))
				return
			}
			e, err := op(r.Context(), id, entrada)
			if err != nil {
				escribirError(w, err)
				return
			}
			escribirJSON(w, exito, e)
		}
	}
	mux.HandleFunc("POST /api/v1/vehiculos/{id}/enlace-motive", enlaceConCuerpo(http.StatusCreated, cmd.CrearEnlaceMotive))
	mux.HandleFunc("PUT /api/v1/vehiculos/{id}/enlace-motive", enlaceConCuerpo(http.StatusOK, cmd.CambiarEnlaceMotive))
	mux.HandleFunc("DELETE /api/v1/vehiculos/{id}/enlace-motive", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			escribirError(w, platformerrors.NewValidacion("id de vehículo inválido"))
			return
		}
		if err := cmd.QuitarEnlaceMotive(r.Context(), id); err != nil {
			escribirError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/v1/enlaces-motive", func(w http.ResponseWriter, r *http.Request) {
		soloVigentes := true // default del contrato
		switch r.URL.Query().Get("solo_vigentes") {
		case "", "true":
		case "false":
			soloVigentes = false
		default:
			escribirError(w, platformerrors.NewValidacion("solo_vigentes debe ser true o false"))
			return
		}
		var cursor *catclient.Cursor
		if raw := r.URL.Query().Get("cursor"); raw != "" {
			cursor = &raw
		}
		pag, err := q.ListarEnlacesMotive(r.Context(), cursor, soloVigentes)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, pag)
	})

	// GET /api/v1/parametros/frescura-posicion — umbral vigente (DEC-159 #16.12).
	mux.HandleFunc("GET /api/v1/parametros/frescura-posicion", func(w http.ResponseWriter, r *http.Request) {
		u, err := q.ObtenerUmbralFrescura(r.Context())
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, u)
	})

	// PUT /api/v1/parametros/frescura-posicion — reemplaza el umbral. La guarda
	// de rol (administrador, coordinador) la aplica el bff, no este servicio.
	mux.HandleFunc("PUT /api/v1/parametros/frescura-posicion", func(w http.ResponseWriter, r *http.Request) {
		var entrada catclient.UmbralFrescuraEntrada
		if err := json.NewDecoder(r.Body).Decode(&entrada); err != nil {
			escribirError(w, platformerrors.NewValidacion("cuerpo inválido"))
			return
		}
		u, err := cmd.FijarUmbralFrescura(r.Context(), entrada)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, u)
	})

	// GET y PUT /api/v1/parametros/alerta-sin-senal — tiempo de alerta de
	// pérdida de señal (DEC-166 #5), misma forma que el umbral de frescura.
	mux.HandleFunc("GET /api/v1/parametros/alerta-sin-senal", func(w http.ResponseWriter, r *http.Request) {
		u, err := q.ObtenerUmbralAlertaSinSenal(r.Context())
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, u)
	})
	mux.HandleFunc("PUT /api/v1/parametros/alerta-sin-senal", func(w http.ResponseWriter, r *http.Request) {
		var entrada catclient.UmbralAlertaSinSenalEntrada
		if err := json.NewDecoder(r.Body).Decode(&entrada); err != nil {
			escribirError(w, platformerrors.NewValidacion("cuerpo inválido"))
			return
		}
		u, err := cmd.FijarUmbralAlertaSinSenal(r.Context(), entrada)
		if err != nil {
			escribirError(w, err)
			return
		}
		escribirJSON(w, http.StatusOK, u)
	})
}

// parsearIDs convierte la lista separada por coma del query param `ids` a UUIDs.
func parsearIDs(raw string) ([]catclient.Id, error) {
	partes := strings.Split(raw, ",")
	ids := make([]catclient.Id, 0, len(partes))
	for _, p := range partes {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		id, err := uuid.Parse(p)
		if err != nil {
			return nil, platformerrors.NewValidacion("id inválido en lote: %s", p)
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, platformerrors.NewValidacion("ids no puede estar vacío")
	}
	return ids, nil
}

// parsearAFecha interpreta el query param `a_fecha` (RFC 3339). Vacío ⇒ nil.
func parsearAFecha(raw string) (*catclient.MarcaTiempo, error) {
	if raw == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, platformerrors.NewValidacion("a_fecha inválida (se espera RFC 3339)")
	}
	return &t, nil
}

// escribirJSON serializa v como JSON con el status dado.
func escribirJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// escribirError traduce un error de la taxonomía de la plataforma a su status
// HTTP (invariante I3: la misma categoría se traduce igual en HTTP y en proceso).
// El `codigo` del contrato es un valor de máquina estable; se deriva de la
// categoría de la plataforma.
func escribirError(w http.ResponseWriter, err error) {
	cat := platformerrors.AsCategory(err)
	escribirJSON(w, cat.HTTPStatus(), catclient.Error{
		Codigo:  codigoDe(cat),
		Mensaje: err.Error(),
	})
}

// codigoDe mapea la categoría de la plataforma a un código de máquina estable en
// snake_case (los consumidores ramifican sobre `codigo`, no sobre `mensaje`).
func codigoDe(c platformerrors.Category) string {
	switch c {
	case platformerrors.CategoryNoAutorizado:
		return "no_autorizado"
	case platformerrors.CategoryNoEncontrado:
		return "no_encontrado"
	case platformerrors.CategoryValidacion:
		return "validacion"
	case platformerrors.CategoryConflicto:
		return "conflicto"
	case platformerrors.CategoryDegradado:
		return "degradado"
	case platformerrors.CategoryRateLimit:
		return "rate_limit"
	default:
		return "roto"
	}
}

// Workers devuelve los workers embebidos del módulo (ADR 29 §6). La raíz decide
// arrancarlos. Hoy es el relay de su outbox, que publica catalogo.actualizado
// para que operacion invalide su caché de aptitud (DT-22), y el republicador del
// estado inicial de los enlaces de Motive (enlace_motive.cambiado, causa
// `republicacion`, que se dispara al arrancar el worker) y el de los parámetros
// (parametro.cambiado con su cambiado_en original, E2-T14); sin BusPublisher la
// lista va vacía. Falta el consumidor de sesion.revocada (DEC-057/058), que
// llega cuando la arista a identidad esté resuelta.
func (m *Module) Workers() []worker.Worker {
	if m.relay == nil {
		return nil
	}
	// El relay va primero; el republicador siembra enlace_motive.cambiado al
	// arrancar (E2-T12) y se puede repetir sin duplicar efectos.
	return []worker.Worker{m.relay, m.republicador, m.republicadorParametros}
}

// Consultas expone los casos de uso que otros módulos consumen en proceso
// (operacion, reportes, bff; mensajeria siempre por HTTP). Tipada SOLO con tipos
// de pf-pkg-contracts, nunca con tipos de internal/ (00 regla).
func (m *Module) Consultas() ConsultasAPI {
	return &consultas{m: m}
}

// ConsultasAPI es la superficie síncrona de catalogos. Cada método corresponde
// 1:1 a un operationId presente en catalogos.yaml de la versión fijada; no hay
// métodos sin operación contractual (00 regla 6).
//
// Expone lo que el contrato tracer.8 ya tiene para catalogos: la superficie de
// vehículos (E5-T1) y custodios (E5-T2) —listado paginado y por lote, lectura
// vigente o a una fecha, y aptitud—, la lectura por lote de los catálogos de
// tipo (E5-T3), y la lectura de contrato/SLA vigente o a una fecha (E5-T4). La
// lectura de un cliente por id devuelve su versión vigente. El átomo
// es `Vehiculo` (ADR 31 §5), no `Unidad`. La aptitud es INFORMATIVA (DEC-055):
// nunca gatea, y se evalúa por el recurso mismo; `clienteID` hoy no acota
// (DEC-143).
type ConsultasAPI interface {
	ObtenerCliente(ctx context.Context, id catclient.Id) (*catclient.Cliente, error)
	// ListarClientes devuelve una página de clientes ACTIVOS vigentes, paginada
	// por cursor (selector de cliente al crear un viaje por Operación, E8-T11).
	// Solo activos (DEC-101 #1); el filtro de alcance del jefe_operativo NO lo
	// aplica catalogos (DEC-101 #2, lo aplican bff/operacion).
	ListarClientes(ctx context.Context, cursor *catclient.Cursor) (*catclient.PaginaClientes, error)
	// ListarClientesPorLote devuelve los clientes vigentes de ids, en un solo
	// viaje (C4), con correo y teléfono. Activos o inactivos (compone nombres
	// de organizaciones existentes, no es el selector); los ids sin versión
	// vigente se omiten.
	ListarClientesPorLote(ctx context.Context, ids []catclient.Id) (*catclient.PaginaClientes, error)
	ObtenerContrato(ctx context.Context, id catclient.Id, aFecha *catclient.MarcaTiempo) (*catclient.Contrato, error)
	ObtenerSla(ctx context.Context, id catclient.Id, aFecha *catclient.MarcaTiempo) (*catclient.Sla, error)
	// ListarVehiculos devuelve una página de vehículos vigentes (paginación por
	// cursor; cursor nil arranca desde el principio).
	ListarVehiculos(ctx context.Context, cursor *catclient.Cursor) (*catclient.PaginaVehiculos, error)
	// ListarVehiculosPorLote devuelve los vehículos vigentes de ids, en un solo
	// viaje (C4): evita el patrón N+1 de los consumidores.
	ListarVehiculosPorLote(ctx context.Context, ids []catclient.Id) (*catclient.PaginaVehiculos, error)
	// ObtenerVehiculo devuelve el vehículo vigente, o el vigente a una fecha
	// cuando aFecha no es nil (C9, lectura probatoria P8).
	ObtenerVehiculo(ctx context.Context, id catclient.Id, aFecha *catclient.MarcaTiempo) (*catclient.Vehiculo, error)
	// AptitudVehiculo y AptitudCustodio devuelven aptitud INFORMATIVA (DEC-055):
	// nunca gatean, y "desconocida" es un valor válido si el dato falta.
	// clienteID se acepta por conformidad de contrato pero hoy no acota: ni el
	// vehículo (DEC-143) ni el custodio pertenecen a un cliente. Queda para
	// evaluar contrato/SLA del cliente si aplica.
	AptitudVehiculo(ctx context.Context, vehiculoID, clienteID catclient.Id) (*catclient.Aptitud, error)
	AptitudCustodio(ctx context.Context, custodioID, clienteID catclient.Id) (*catclient.Aptitud, error)
	// ListarCustodios devuelve una página de custodios vigentes (paginación por
	// cursor; cursor nil arranca desde el principio).
	ListarCustodios(ctx context.Context, cursor *catclient.Cursor) (*catclient.PaginaCustodios, error)
	// ListarCustodiosPorLote devuelve los custodios vigentes de ids, en un solo
	// viaje (C4): evita el patrón N+1 de los consumidores.
	ListarCustodiosPorLote(ctx context.Context, ids []catclient.Id) (*catclient.PaginaCustodios, error)
	// ObtenerCustodio devuelve el custodio vigente, o el vigente a una fecha
	// cuando aFecha no es nil (C9, lectura probatoria P8).
	ObtenerCustodio(ctx context.Context, id catclient.Id, aFecha *catclient.MarcaTiempo) (*catclient.Custodio, error)
	// ListarValoresCatalogo devuelve una página de valores vigentes de uno de los
	// cinco catálogos de tipo de V1 (E5-T3), paginada por cursor; cursor nil
	// arranca desde el principio. Un `tipo` fuera del enum es error de validación.
	ListarValoresCatalogo(ctx context.Context, tipo catclient.TipoCatalogo, cursor *catclient.Cursor) (*catclient.PaginaValoresCatalogo, error)
	// ListarGps devuelve una página de dispositivos GPS ACTIVOS, paginada por
	// cursor (selector de la ficha técnica, E8-T12 / DEC-104 #5); cursor nil
	// arranca desde el principio. Un cursor que no es id es error de validación.
	ListarGps(ctx context.Context, cursor *catclient.Cursor) (*catclient.PaginaGps, error)
	// ObtenerUmbralFrescura devuelve el umbral de frescura de la posición GPS
	// (obtenerUmbralFrescura, DEC-159 #16.12): 300 s si nadie lo ha fijado.
	ObtenerUmbralFrescura(ctx context.Context) (*catclient.UmbralFrescura, error)

	// ObtenerUmbralAlertaSinSenal devuelve el tiempo de alerta de pérdida de
	// señal (obtenerUmbralAlertaSinSenal, DEC-166 #5): 90 s si nadie lo ha fijado (0019; 0017 sembró 60).
	ObtenerUmbralAlertaSinSenal(ctx context.Context) (*catclient.UmbralAlertaSinSenal, error)
	// ObtenerEnlaceMotiveVehiculo devuelve el enlace vigente del vehículo con
	// Motive (Vigente nil si no tiene: «pendiente de enlazar», no error) y las
	// vigencias cerradas, de la más reciente a la más antigua
	// (obtenerEnlaceMotiveVehiculo, DEC-163). NoEncontrado si el vehículo no existe.
	ObtenerEnlaceMotiveVehiculo(ctx context.Context, vehiculoID catclient.Id) (*catclient.EnlaceMotiveVehiculo, error)
	// ListarEnlacesMotive devuelve una página de enlaces ordenada por enlace_id,
	// con cursor por enlace_id (listarEnlacesMotive). soloVigentes=true es el
	// default del contrato; el cursor solo vale con el mismo valor con que se
	// obtuvo. Un cursor que no es id es Validacion.
	ListarEnlacesMotive(ctx context.Context, cursor *catclient.Cursor, soloVigentes bool) (*catclient.PaginaEnlacesMotive, error)
}

// ComandosAPI es la superficie de ESCRITURA administrativa de catalogos (E5,
// brecha C7). Separada de ConsultasAPI (solo lectura) porque mutar un vehículo
// crea una nueva versión y emite `catalogo.actualizado` en la misma transacción
// (P17), una responsabilidad distinta de leer.
type ComandosAPI interface {
	// CrearVehiculo da de alta un vehículo (versión 1). Ignora
	// VehiculoEntrada.ClienteId: la flota es de AI27, no de un cliente (DEC-143).
	CrearVehiculo(ctx context.Context, e catclient.VehiculoEntrada) (*catclient.Vehiculo, error)
	// ActualizarVehiculo crea una nueva versión con los campos presentes, sin
	// sobrescribir la anterior (P8).
	ActualizarVehiculo(ctx context.Context, id catclient.Id, c catclient.VehiculoCambios) (*catclient.Vehiculo, error)
	// CrearCustodio da de alta un custodio (versión 1). Igual que vehículo, no
	// toma cliente_id: el custodio no pertenece a un cliente.
	CrearCustodio(ctx context.Context, e catclient.CustodioEntrada) (*catclient.Custodio, error)
	// ActualizarCustodio crea una nueva versión con los campos presentes, sin
	// sobrescribir la anterior (P8).
	ActualizarCustodio(ctx context.Context, id catclient.Id, c catclient.CustodioCambios) (*catclient.Custodio, error)
	// CrearValorCatalogo da de alta un valor en el catálogo `tipo` (versión 1).
	// El `tipo` viaja en la ruta, no en el cuerpo (contrato tracer.8).
	CrearValorCatalogo(ctx context.Context, tipo catclient.TipoCatalogo, e catclient.ValorCatalogoEntrada) (*catclient.ValorCatalogo, error)
	// ActualizarValorCatalogo crea una nueva versión con los campos presentes, sin
	// sobrescribir la anterior (P8). Desactivar un valor es enviar estado
	// `inactivo` por esta vía: no rompe los registros históricos (E5-HU-023).
	ActualizarValorCatalogo(ctx context.Context, tipo catclient.TipoCatalogo, id catclient.Id, c catclient.ValorCatalogoCambios) (*catclient.ValorCatalogo, error)
	// CrearContrato da de alta un contrato (versión 1) para un cliente. clienteID
	// se toma del cuerpo (ContratoEntrada.ClienteId). INFORMATIVO en V1 (DEC-022
	// #4): no condiciona ningún flujo de E1.
	CrearContrato(ctx context.Context, e catclient.ContratoEntrada) (*catclient.Contrato, error)
	// ActualizarContrato crea una nueva versión con los campos presentes, sin
	// sobrescribir la anterior (P8): la versión previa sigue consultable con
	// `?a_fecha`.
	ActualizarContrato(ctx context.Context, id catclient.Id, c catclient.ContratoCambios) (*catclient.Contrato, error)
	// CrearSla da de alta un SLA (versión 1) de un contrato. contratoID se toma
	// del cuerpo (SlaEntrada.ContratoId). INFORMATIVO en V1 (DEC-022 #4 / DEC-025):
	// se registra, no se vigila ni alerta.
	CrearSla(ctx context.Context, e catclient.SlaEntrada) (*catclient.Sla, error)
	// ActualizarSla crea una nueva versión con los campos presentes, sin
	// sobrescribir la anterior (P8): la versión previa sigue consultable con
	// `?a_fecha`.
	ActualizarSla(ctx context.Context, id catclient.Id, c catclient.SlaCambios) (*catclient.Sla, error)
	// CrearCliente da de alta la organización cliente con el id de su tenant en
	// identidad (DEC-144 #2), en estado activo. Idempotente por id: si ya existe
	// devuelve el guardado sin modificarlo y creado=false (200); si no, creado=true
	// (201). Nombre, correo (con `@`) y teléfono obligatorios (DEC-139 #2): si
	// faltan, Validacion. No revisa rol: la guarda es del bff.
	CrearCliente(ctx context.Context, id catclient.Id, e catclient.ClienteEntrada) (cl *catclient.Cliente, creado bool, err error)
	// ActualizarCliente crea una nueva versión con los campos presentes (P8).
	// Desactivar es estado inactivo. No bloquea reactivar: la terminalidad de la
	// organización la aplica el bff (DEC-139 #4).
	ActualizarCliente(ctx context.Context, id catclient.Id, c catclient.ClienteCambios) (*catclient.Cliente, error)
	// FijarUmbralFrescura reemplaza el umbral de frescura (fijarUmbralFrescura,
	// DEC-159 #16.12) y emite catalogo.actualizado (entidad `parametro`,
	// entidad_id `frescura-posicion`) en la misma tx. umbral_segundos < 1 es
	// Validacion (400). La guarda de rol es del bff.
	FijarUmbralFrescura(ctx context.Context, e catclient.UmbralFrescuraEntrada) (*catclient.UmbralFrescura, error)

	// FijarUmbralAlertaSinSenal reemplaza el tiempo de alerta
	// (fijarUmbralAlertaSinSenal, DEC-166 #5) y emite catalogo.actualizado
	// (entidad `parametro`, entidad_id `alerta-sin-senal`) y parametro.cambiado en
	// la misma tx. umbral_segundos fuera de 1..2147483647 es validación (400).
	FijarUmbralAlertaSinSenal(ctx context.Context, e catclient.UmbralAlertaSinSenalEntrada) (*catclient.UmbralAlertaSinSenal, error)
	// CrearEnlaceMotive abre el enlace del vehículo con un vehicle_id de Motive
	// (crearEnlaceMotive, DEC-163): publica enlace_motive.cambiado (alta) en la
	// misma tx. Validacion si vehicle_id va vacío o con espacios (también
	// Unicode); luego NoEncontrado si el vehículo no existe; Conflicto si está
	// inactivo, si ya tiene enlace vigente o si el vehicle_id ya está enlazado a
	// otro vehículo. La guarda de rol es del bff.
	CrearEnlaceMotive(ctx context.Context, vehiculoID catclient.Id, e catclient.EnlaceMotiveEntrada) (*catclient.EnlaceMotive, error)
	// CambiarEnlaceMotive cierra la vigencia y abre otra (cambiarEnlaceMotive):
	// dos eventos, con vigente_hasta del cierre igual al vigente_desde de la
	// apertura. Idempotente si el vehicle_id ya es el vigente (sin evento).
	// Mismos 400/404/409 que crear, y NoEncontrado si no hay enlace vigente.
	CambiarEnlaceMotive(ctx context.Context, vehiculoID catclient.Id, e catclient.EnlaceMotiveEntrada) (*catclient.EnlaceMotive, error)
	// QuitarEnlaceMotive cierra la vigencia sin borrarla (quitarEnlaceMotive).
	// NoEncontrado si el vehículo no existe o no tiene enlace vigente.
	QuitarEnlaceMotive(ctx context.Context, vehiculoID catclient.Id) error
}

// Comandos expone la superficie de escritura administrativa.
func (m *Module) Comandos() ComandosAPI {
	return &comandos{m: m}
}

// consultas implementa ConsultasAPI delegando en los casos de uso del módulo.
// Todos los métodos están implementados.
type consultas struct {
	m *Module
}

func (c *consultas) ObtenerCliente(ctx context.Context, id catclient.Id) (*catclient.Cliente, error) {
	cl, err := c.m.clientes.Obtener(ctx, id)
	if errors.Is(err, clientes.ErrClienteNoEncontrado) {
		return nil, platformerrors.NewNoEncontrado("cliente no encontrado")
	}
	if err != nil {
		return nil, err
	}
	return &cl, nil
}

func (c *consultas) ListarClientes(ctx context.Context, cursor *catclient.Cursor) (*catclient.PaginaClientes, error) {
	pag, err := c.m.clientes.Listar(ctx, cursor)
	if err != nil {
		return nil, err
	}
	return &pag, nil
}

func (c *consultas) ListarClientesPorLote(ctx context.Context, ids []catclient.Id) (*catclient.PaginaClientes, error) {
	pag, err := c.m.clientes.ListarPorLote(ctx, ids)
	if err != nil {
		return nil, err
	}
	return &pag, nil
}

func (c *consultas) ListarGps(ctx context.Context, cursor *catclient.Cursor) (*catclient.PaginaGps, error) {
	pag, err := c.m.gps.Listar(ctx, cursor)
	if errors.Is(err, gps.ErrCursorInvalido) {
		return nil, platformerrors.NewValidacion("cursor inválido")
	}
	if err != nil {
		return nil, err
	}
	return &pag, nil
}

func (c *consultas) ObtenerContrato(ctx context.Context, id catclient.Id, aFecha *catclient.MarcaTiempo) (*catclient.Contrato, error) {
	ct, err := c.m.contratos.Obtener(ctx, id, aFecha)
	if errors.Is(err, clientes.ErrContratoNoEncontrado) {
		return nil, platformerrors.NewNoEncontrado("contrato no encontrado")
	}
	if err != nil {
		return nil, err
	}
	return &ct, nil
}

func (c *consultas) ObtenerSla(ctx context.Context, id catclient.Id, aFecha *catclient.MarcaTiempo) (*catclient.Sla, error) {
	s, err := c.m.sla.Obtener(ctx, id, aFecha)
	if errors.Is(err, sla.ErrNoEncontrado) {
		return nil, platformerrors.NewNoEncontrado("sla no encontrado")
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func (c *consultas) ListarVehiculos(ctx context.Context, cursor *catclient.Cursor) (*catclient.PaginaVehiculos, error) {
	pag, err := c.m.vehiculos.Listar(ctx, cursor)
	if err != nil {
		return nil, err
	}
	return &pag, nil
}

func (c *consultas) ListarVehiculosPorLote(ctx context.Context, ids []catclient.Id) (*catclient.PaginaVehiculos, error) {
	pag, err := c.m.vehiculos.ListarPorLote(ctx, ids)
	if err != nil {
		return nil, err
	}
	return &pag, nil
}

func (c *consultas) ObtenerVehiculo(ctx context.Context, id catclient.Id, aFecha *catclient.MarcaTiempo) (*catclient.Vehiculo, error) {
	v, err := c.m.vehiculos.Obtener(ctx, id, aFecha)
	if errors.Is(err, vehiculos.ErrNoEncontrado) {
		return nil, platformerrors.NewNoEncontrado("vehículo no encontrado")
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (c *consultas) AptitudVehiculo(ctx context.Context, vehiculoID, clienteID catclient.Id) (*catclient.Aptitud, error) {
	ap, err := c.m.vehiculos.Aptitud(ctx, vehiculoID, clienteID, time.Now())
	if errors.Is(err, vehiculos.ErrNoEncontrado) {
		// Traducción a la taxonomía de la plataforma (I3): no encontrado ⇒ 404.
		return nil, platformerrors.NewNoEncontrado("vehículo no encontrado")
	}
	if err != nil {
		return nil, err
	}
	return &ap, nil
}

func (c *consultas) ListarCustodios(ctx context.Context, cursor *catclient.Cursor) (*catclient.PaginaCustodios, error) {
	pag, err := c.m.custodios.Listar(ctx, cursor)
	if err != nil {
		return nil, err
	}
	return &pag, nil
}

func (c *consultas) ListarCustodiosPorLote(ctx context.Context, ids []catclient.Id) (*catclient.PaginaCustodios, error) {
	pag, err := c.m.custodios.ListarPorLote(ctx, ids)
	if err != nil {
		return nil, err
	}
	return &pag, nil
}

func (c *consultas) ObtenerCustodio(ctx context.Context, id catclient.Id, aFecha *catclient.MarcaTiempo) (*catclient.Custodio, error) {
	cst, err := c.m.custodios.Obtener(ctx, id, aFecha)
	if errors.Is(err, custodios.ErrNoEncontrado) {
		return nil, platformerrors.NewNoEncontrado("custodio no encontrado")
	}
	if err != nil {
		return nil, err
	}
	return &cst, nil
}

// AptitudCustodio devuelve aptitud INFORMATIVA del custodio (DEC-055). clienteID
// se recibe por conformidad con el contrato pero NO acota la evaluación.
func (c *consultas) AptitudCustodio(ctx context.Context, custodioID, clienteID catclient.Id) (*catclient.Aptitud, error) {
	_ = clienteID // aceptado pero no usado en V1 (pendiente de decisión de modelado)
	ap, err := c.m.custodios.Aptitud(ctx, custodioID)
	if errors.Is(err, custodios.ErrNoEncontrado) {
		return nil, platformerrors.NewNoEncontrado("custodio no encontrado")
	}
	if err != nil {
		return nil, err
	}
	return &ap, nil
}

func (c *consultas) ListarValoresCatalogo(ctx context.Context, tipo catclient.TipoCatalogo, cursor *catclient.Cursor) (*catclient.PaginaValoresCatalogo, error) {
	pag, err := c.m.tipos.Listar(ctx, tipo, cursor)
	if errors.Is(err, tipos.ErrTipoInvalido) {
		return nil, platformerrors.NewValidacion("tipo de catálogo inválido")
	}
	if err != nil {
		return nil, err
	}
	return &pag, nil
}

// comandos implementa ComandosAPI delegando en el repositorio de cada
// sub-módulo. La escritura de vehículos ya está implementada (C7).
type comandos struct {
	m *Module
}

func (c *comandos) CrearVehiculo(ctx context.Context, e catclient.VehiculoEntrada) (*catclient.Vehiculo, error) {
	v, err := c.m.vehiculos.Crear(ctx, e)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (c *comandos) ActualizarVehiculo(ctx context.Context, id catclient.Id, cambios catclient.VehiculoCambios) (*catclient.Vehiculo, error) {
	v, err := c.m.vehiculos.Actualizar(ctx, id, cambios, time.Now())
	if errors.Is(err, vehiculos.ErrNoEncontrado) {
		return nil, platformerrors.NewNoEncontrado("vehículo no encontrado")
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (c *comandos) CrearCustodio(ctx context.Context, e catclient.CustodioEntrada) (*catclient.Custodio, error) {
	cst, err := c.m.custodios.Crear(ctx, e)
	if err != nil {
		return nil, err
	}
	return &cst, nil
}

func (c *comandos) ActualizarCustodio(ctx context.Context, id catclient.Id, cambios catclient.CustodioCambios) (*catclient.Custodio, error) {
	cst, err := c.m.custodios.Actualizar(ctx, id, cambios, time.Now())
	if errors.Is(err, custodios.ErrNoEncontrado) {
		return nil, platformerrors.NewNoEncontrado("custodio no encontrado")
	}
	if err != nil {
		return nil, err
	}
	return &cst, nil
}

func (c *comandos) CrearValorCatalogo(ctx context.Context, tipo catclient.TipoCatalogo, e catclient.ValorCatalogoEntrada) (*catclient.ValorCatalogo, error) {
	v, err := c.m.tipos.Crear(ctx, tipo, e)
	if errors.Is(err, tipos.ErrTipoInvalido) {
		return nil, platformerrors.NewValidacion("tipo de catálogo inválido")
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (c *comandos) ActualizarValorCatalogo(ctx context.Context, tipo catclient.TipoCatalogo, id catclient.Id, cambios catclient.ValorCatalogoCambios) (*catclient.ValorCatalogo, error) {
	v, err := c.m.tipos.Actualizar(ctx, tipo, id, cambios, time.Now())
	if errors.Is(err, tipos.ErrTipoInvalido) {
		return nil, platformerrors.NewValidacion("tipo de catálogo inválido")
	}
	if errors.Is(err, tipos.ErrNoEncontrado) {
		return nil, platformerrors.NewNoEncontrado("valor de catálogo no encontrado")
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (c *comandos) CrearContrato(ctx context.Context, e catclient.ContratoEntrada) (*catclient.Contrato, error) {
	ct, err := c.m.contratos.Crear(ctx, e)
	if err != nil {
		return nil, err
	}
	return &ct, nil
}

func (c *comandos) ActualizarContrato(ctx context.Context, id catclient.Id, cambios catclient.ContratoCambios) (*catclient.Contrato, error) {
	ct, err := c.m.contratos.Actualizar(ctx, id, cambios, time.Now())
	if errors.Is(err, clientes.ErrContratoNoEncontrado) {
		return nil, platformerrors.NewNoEncontrado("contrato no encontrado")
	}
	if err != nil {
		return nil, err
	}
	return &ct, nil
}

func (c *comandos) CrearSla(ctx context.Context, e catclient.SlaEntrada) (*catclient.Sla, error) {
	s, err := c.m.sla.Crear(ctx, e)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func (c *comandos) ActualizarSla(ctx context.Context, id catclient.Id, cambios catclient.SlaCambios) (*catclient.Sla, error) {
	s, err := c.m.sla.Actualizar(ctx, id, cambios, time.Now())
	if errors.Is(err, sla.ErrNoEncontrado) {
		return nil, platformerrors.NewNoEncontrado("sla no encontrado")
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func (c *comandos) CrearCliente(ctx context.Context, id catclient.Id, e catclient.ClienteEntrada) (*catclient.Cliente, bool, error) {
	cl, creado, err := c.m.clientes.Crear(ctx, id, e)
	if errors.Is(err, clientes.ErrClienteInvalido) {
		return nil, false, platformerrors.NewValidacion("%s", err.Error())
	}
	if err != nil {
		return nil, false, err
	}
	return &cl, creado, nil
}

func (c *comandos) ActualizarCliente(ctx context.Context, id catclient.Id, cambios catclient.ClienteCambios) (*catclient.Cliente, error) {
	cl, err := c.m.clientes.Actualizar(ctx, id, cambios, time.Now())
	if errors.Is(err, clientes.ErrClienteInvalido) {
		return nil, platformerrors.NewValidacion("%s", err.Error())
	}
	if errors.Is(err, clientes.ErrClienteNoEncontrado) {
		return nil, platformerrors.NewNoEncontrado("cliente no encontrado")
	}
	if err != nil {
		return nil, err
	}
	return &cl, nil
}

func (c *consultas) ObtenerUmbralFrescura(ctx context.Context) (*catclient.UmbralFrescura, error) {
	u, err := c.m.parametros.Obtener(ctx)
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (c *comandos) FijarUmbralFrescura(ctx context.Context, e catclient.UmbralFrescuraEntrada) (*catclient.UmbralFrescura, error) {
	u, err := c.m.parametros.Fijar(ctx, e)
	if errors.Is(err, parametros.ErrUmbralInvalido) {
		return nil, platformerrors.NewValidacion("umbral_segundos debe ser un entero entre 1 y 2147483647")
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (c *consultas) ObtenerUmbralAlertaSinSenal(ctx context.Context) (*catclient.UmbralAlertaSinSenal, error) {
	u, err := c.m.parametros.ObtenerAlerta(ctx)
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (c *comandos) FijarUmbralAlertaSinSenal(ctx context.Context, e catclient.UmbralAlertaSinSenalEntrada) (*catclient.UmbralAlertaSinSenal, error) {
	u, err := c.m.parametros.FijarAlerta(ctx, e)
	if errors.Is(err, parametros.ErrUmbralInvalido) {
		return nil, platformerrors.NewValidacion("umbral_segundos debe ser un entero entre 1 y 2147483647")
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// errorEnlace traduce los errores de dominio de enlaces a la taxonomía de la
// plataforma (misma categoría por HTTP y en proceso, I3).
func errorEnlace(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, enlaces.ErrVehiculoNoEncontrado):
		return platformerrors.NewNoEncontrado("vehículo no encontrado")
	case errors.Is(err, enlaces.ErrVehiculoInactivo):
		return platformerrors.NewConflicto("el vehículo está inactivo: no se le puede enlazar un vehículo de Motive")
	case errors.Is(err, enlaces.ErrVehicleIDInvalido):
		return platformerrors.NewValidacion("vehicle_id es obligatorio y no puede contener espacios")
	case errors.Is(err, enlaces.ErrVehiculoYaEnlazado):
		return platformerrors.NewConflicto("el vehículo ya tiene un enlace vigente: se cambia, no se crea")
	case errors.Is(err, enlaces.ErrVehicleIDEnUso):
		return platformerrors.NewConflicto("el vehicle_id de Motive ya está enlazado a otro vehículo")
	case errors.Is(err, enlaces.ErrSinEnlace):
		return platformerrors.NewNoEncontrado("el vehículo no tiene enlace vigente")
	case errors.Is(err, enlaces.ErrCursorInvalido):
		return platformerrors.NewValidacion("cursor inválido")
	}
	return err
}

func (c *consultas) ObtenerEnlaceMotiveVehiculo(ctx context.Context, vehiculoID catclient.Id) (*catclient.EnlaceMotiveVehiculo, error) {
	e, err := c.m.enlaces.Obtener(ctx, vehiculoID)
	if err != nil {
		return nil, errorEnlace(err)
	}
	return &e, nil
}

func (c *consultas) ListarEnlacesMotive(ctx context.Context, cursor *catclient.Cursor, soloVigentes bool) (*catclient.PaginaEnlacesMotive, error) {
	pag, err := c.m.enlaces.Listar(ctx, cursor, soloVigentes)
	if err != nil {
		return nil, errorEnlace(err)
	}
	return &pag, nil
}

func (c *comandos) CrearEnlaceMotive(ctx context.Context, vehiculoID catclient.Id, e catclient.EnlaceMotiveEntrada) (*catclient.EnlaceMotive, error) {
	en, err := c.m.enlaces.Crear(ctx, vehiculoID, e.VehicleId, time.Now())
	if err != nil {
		return nil, errorEnlace(err)
	}
	return &en, nil
}

func (c *comandos) CambiarEnlaceMotive(ctx context.Context, vehiculoID catclient.Id, e catclient.EnlaceMotiveEntrada) (*catclient.EnlaceMotive, error) {
	en, err := c.m.enlaces.Cambiar(ctx, vehiculoID, e.VehicleId, time.Now())
	if err != nil {
		return nil, errorEnlace(err)
	}
	return &en, nil
}

func (c *comandos) QuitarEnlaceMotive(ctx context.Context, vehiculoID catclient.Id) error {
	return errorEnlace(c.m.enlaces.Quitar(ctx, vehiculoID, time.Now()))
}
