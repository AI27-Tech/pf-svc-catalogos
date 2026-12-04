package enlaces

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	catclient "github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/catalogos"
	"github.com/AI27-Tech/pf-pkg-platform-go/outbox"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// TipoEvento es el tipo del evento que publica cada vigencia que se abre o
	// se cierra. Está en registro.tipos.yaml de tracer.53 (consumidor: procesamiento).
	TipoEvento = "enlace_motive.cambiado"
	// FuenteMotive es la única procedencia del vehículo externo hoy.
	FuenteMotive = "motive"

	// Valores de `causa` del evento (y de `causa_cierre` de la fila cerrada).
	CausaAlta          = "alta"
	CausaCambio        = "cambio"
	CausaQuitado       = "quitado"
	CausaBajaVehiculo  = "baja_vehiculo"
	CausaRepublicacion = "republicacion"

	// pagina es el tamaño de página del listado por cursor.
	pagina = 50

	// Nombres de los índices únicos parciales de 0015 (para traducir 23505).
	idxPorVehiculo = "un_enlace_motive_vigente_por_vehiculo"
	idxPorVehicle  = "un_enlace_motive_vigente_por_vehicle_id"

	// intentosBloqueo acota los reintentos de bloquearVehiculo; intentosTx, los de
	// una transacción que Postgres aborta por interbloqueo.
	intentosBloqueo = 3
	intentosTx      = 3

	columnas = `enlace_id, fuente, vehicle_id, vehiculo_id, vigente_desde, vigente_hasta, causa_cierre`
)

// Errores de dominio. El adaptador (catalogos.go) los traduce a la taxonomía de
// la plataforma, igual que los demás sub-módulos.
var (
	ErrVehiculoNoEncontrado = errors.New("enlaces: vehículo no encontrado")
	ErrVehiculoInactivo     = errors.New("enlaces: vehículo inactivo")
	ErrVehicleIDInvalido    = errors.New("enlaces: vehicle_id inválido")
	ErrVehiculoYaEnlazado   = errors.New("enlaces: el vehículo ya tiene un enlace vigente")
	ErrVehicleIDEnUso       = errors.New("enlaces: el vehicle_id ya está enlazado a otro vehículo")
	ErrSinEnlace            = errors.New("enlaces: el vehículo no tiene enlace vigente")
	ErrCursorInvalido       = errors.New("enlaces: cursor inválido")
)

// Consultas es la superficie de LECTURA: Query y QueryRow (sustituible en pruebas).
type Consultas interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Comandos es la superficie de ESCRITURA: además abre transacciones, porque la
// vigencia y su evento se comprometen juntos (P17). La implementa *pgxpool.Pool.
type Comandos interface {
	Consultas
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Repositorio lee y escribe las vigencias del enlace.
type Repositorio struct {
	db  Comandos
	pub *outbox.Publisher
}

// NewRepositorio construye el repositorio sobre el pool de svc_catalogos.
func NewRepositorio(db Comandos) *Repositorio {
	return &Repositorio{db: db, pub: outbox.NewPublisher()}
}

// ValidarVehicleID exige un identificador de Motive no vacío, UTF-8 válido y sin
// espacios en blanco, incluidos los Unicode (NBSP, U+2003, U+3000, …) y U+FEFF:
// el `\S` de Go (RE2) y el de JS difieren, así que el contrato avisa que el
// servidor rechaza más de lo que el `pattern` del cliente detecta. El NUL se
// rechaza porque Postgres no lo admite en TEXT.
func ValidarVehicleID(s string) error {
	if s == "" || !utf8.ValidString(s) {
		return ErrVehicleIDInvalido
	}
	for _, r := range s {
		if unicode.IsSpace(r) || r == '\uFEFF' || r == 0 {
			return ErrVehicleIDInvalido
		}
	}
	return nil
}

// shortcut: vigente_desde y vigente_hasta salen del reloj de la aplicación
// (time.Now() del llamador), no de now() de la base; réplicas con relojes
// desfasados pueden traslapar unos milisegundos una vigencia nueva con el cierre
// previo. El consumidor resuelve por vigente_desde más reciente. Subir a now()
// de la base si se observa.
// ahoraMicro trunca a microsegundos, la precisión de timestamptz: lo que se
// guarda y lo que viaja en el evento deben ser el mismo instante.
func ahoraMicro(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

// instanteDeCierre devuelve el instante en que cerrar una vigencia abierta en
// `desde`: ahora, salvo que el reloj no avance (o retroceda) respecto de la
// apertura; el intervalo [desde, hasta) no puede quedar vacío ni invertido.
func instanteDeCierre(ahora, desde time.Time) time.Time {
	ahora = ahoraMicro(ahora)
	if !ahora.After(desde) {
		return desde.Add(time.Microsecond)
	}
	return ahora
}

func marca(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// publicar escribe `enlace_motive.cambiado` con la fila COMPLETA de la vigencia
// (no un delta), en la tx del cambio. cambiadoEn es el instante del cambio de
// esta fila; ocurridoEn, el del hecho de publicar (difiere en una republicación).
// El payload sigue el mensaje EnlaceMotiveCambiado (JSON snake_case, tiempos
// RFC 3339); vigente_hasta se omite mientras la vigencia está abierta.
func publicar(ctx context.Context, pub *outbox.Publisher, tx pgx.Tx, e catclient.EnlaceMotive, causa string, cambiadoEn, ocurridoEn time.Time) error {
	payload := map[string]any{
		"enlace_id":     e.Id.String(),
		"fuente":        e.Fuente,
		"vehicle_id":    e.VehicleId,
		"vehiculo_id":   e.VehiculoId.String(),
		"vigente_desde": marca(e.VigenteDesde),
		"causa":         causa,
		"cambiado_en":   marca(cambiadoEn),
	}
	if e.VigenteHasta != nil {
		payload["vigente_hasta"] = marca(*e.VigenteHasta)
	}
	return pub.Publish(ctx, tx, outbox.Event{
		Tipo:         TipoEvento,
		Version:      1,
		AgregadoID:   e.Id.String(), // clave de orden = enlace_id
		Sensibilidad: outbox.SensibilidadAmplia,
		OcurridoEn:   ocurridoEn,
		Payload:      payload,
	})
}

func escanear(row pgx.Row) (catclient.EnlaceMotive, error) {
	var e catclient.EnlaceMotive
	if err := row.Scan(&e.Id, &e.Fuente, &e.VehicleId, &e.VehiculoId, &e.VigenteDesde, &e.VigenteHasta, &e.CausaCierre); err != nil {
		return catclient.EnlaceMotive{}, err
	}
	e.VigenteDesde = e.VigenteDesde.UTC()
	if e.VigenteHasta != nil {
		h := e.VigenteHasta.UTC()
		e.VigenteHasta = &h
	}
	return e, nil
}

func escanearFilas(rows pgx.Rows) ([]catclient.EnlaceMotive, error) {
	defer rows.Close()
	out := []catclient.EnlaceMotive{}
	for rows.Next() {
		e, err := escanear(rows)
		if err != nil {
			return nil, fmt.Errorf("enlaces: escanear: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("enlaces: filas: %w", err)
	}
	return out, nil
}

// bloquearVehiculo toma la fila vigente del vehículo (FOR UPDATE) y devuelve su
// estado. Serializa las operaciones del enlace con la baja del vehículo, que
// bloquea la misma fila. Si una escritura concurrente reemplazó la versión
// mientras esperábamos, el SELECT no ve la fila nueva (snapshot de la
// sentencia); el siguiente intento sí. Cada espera puede topar con otra versión
// nueva, así que se reintenta de forma acotada antes de dar 404.
func bloquearVehiculo(ctx context.Context, tx pgx.Tx, id uuid.UUID) (string, error) {
	for range intentosBloqueo {
		var estado string
		err := tx.QueryRow(ctx, `
			SELECT estado FROM catalogos.vehiculo
			 WHERE id = $1 AND vigente_hasta IS NULL
			 FOR UPDATE`, id).Scan(&estado)
		if err == nil {
			return estado, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("enlaces: bloquear vehículo: %w", err)
		}
	}
	return "", ErrVehiculoNoEncontrado
}

// vigenteDe devuelve la vigencia abierta del vehículo, o nil si no tiene.
func vigenteDe(ctx context.Context, tx pgx.Tx, vehiculoID uuid.UUID) (*catclient.EnlaceMotive, error) {
	e, err := escanear(tx.QueryRow(ctx, `
		SELECT `+columnas+` FROM catalogos.enlace_motive
		 WHERE vehiculo_id = $1 AND vigente_hasta IS NULL
		 FOR UPDATE`, vehiculoID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("enlaces: leer vigente: %w", err)
	}
	return &e, nil
}

// cerrar fija vigente_hasta y causa_cierre de la vigencia (único UPDATE
// permitido, P8) y publica el evento de cierre. Devuelve la fila cerrada.
func cerrar(ctx context.Context, pub *outbox.Publisher, tx pgx.Tx, e catclient.EnlaceMotive, hasta time.Time, causa string) (catclient.EnlaceMotive, error) {
	if _, err := tx.Exec(ctx, `
		UPDATE catalogos.enlace_motive SET vigente_hasta = $1, causa_cierre = $2
		 WHERE enlace_id = $3 AND vigente_hasta IS NULL`, hasta, causa, e.Id); err != nil {
		return catclient.EnlaceMotive{}, fmt.Errorf("enlaces: cerrar vigencia: %w", err)
	}
	e.VigenteHasta = &hasta
	e.CausaCierre = &causa
	if err := publicar(ctx, pub, tx, e, causa, hasta, hasta); err != nil {
		return catclient.EnlaceMotive{}, err
	}
	return e, nil
}

// abrir inserta una vigencia nueva desde `desde` y publica el evento de apertura.
func abrir(ctx context.Context, pub *outbox.Publisher, tx pgx.Tx, vehiculoID uuid.UUID, vehicleID string, desde time.Time, causa string) (catclient.EnlaceMotive, error) {
	e := catclient.EnlaceMotive{
		Id: uuid.New(), Fuente: FuenteMotive, VehicleId: vehicleID,
		VehiculoId: vehiculoID, VigenteDesde: desde,
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO catalogos.enlace_motive
		  (enlace_id, fuente, vehicle_id, vehiculo_id, vigente_desde, causa)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		e.Id, e.Fuente, e.VehicleId, e.VehiculoId, desde, causa); err != nil {
		return catclient.EnlaceMotive{}, fmt.Errorf("enlaces: abrir vigencia: %w", err)
	}
	if err := publicar(ctx, pub, tx, e, causa, desde, desde); err != nil {
		return catclient.EnlaceMotive{}, err
	}
	return e, nil
}

// vehicleIDEnUso indica si el vehicle_id ya está enlazado de forma vigente.
func vehicleIDEnUso(ctx context.Context, tx pgx.Tx, vehicleID string) (bool, error) {
	var en bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM catalogos.enlace_motive
		                WHERE fuente = $1 AND vehicle_id = $2 AND vigente_hasta IS NULL)`,
		FuenteMotive, vehicleID).Scan(&en)
	if err != nil {
		return false, fmt.Errorf("enlaces: buscar vehicle_id: %w", err)
	}
	return en, nil
}

// traducirUnico convierte una violación de los índices únicos de 0015 (carrera
// que el chequeo previo no vio) en el error de dominio correspondiente.
func traducirUnico(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		switch pg.ConstraintName {
		case idxPorVehiculo:
			return ErrVehiculoYaEnlazado
		case idxPorVehicle:
			return ErrVehicleIDEnUso
		}
	}
	return err
}

// esInterbloqueo indica si Postgres abortó la tx por deadlock (40P01).
func esInterbloqueo(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "40P01"
}

// esDominio indica si err es uno de los errores de dominio (no se envuelve).
func esDominio(err error) bool {
	for _, d := range []error{ErrVehiculoNoEncontrado, ErrVehiculoInactivo, ErrVehicleIDInvalido,
		ErrVehiculoYaEnlazado, ErrVehicleIDEnUso, ErrSinEnlace} {
		if errors.Is(err, d) {
			return true
		}
	}
	return false
}

// ejecutar corre fn en una tx con el vehículo bloqueado y activo, y normaliza el
// error: los de dominio salen tal cual; el resto se envuelve con la operación.
//
// Un interbloqueo (40P01) aborta la tx entera sin efectos: se reintenta hasta
// intentosTx veces. shortcut: el orden de locks (vehículo y luego enlace) no
// debería producir ciclos; si tras los reintentos persiste, sale como error
// genérico (500). Subir a 409 si se observa en producción.
func (r *Repositorio) ejecutar(ctx context.Context, op string, vehiculoID uuid.UUID, exigirActivo bool, fn func(tx pgx.Tx) error) error {
	var err error
	for range intentosTx {
		err = pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
			estado, err := bloquearVehiculo(ctx, tx, vehiculoID)
			if err != nil {
				return err
			}
			if exigirActivo && estado != string(catclient.VehiculoEstadoActiva) {
				return ErrVehiculoInactivo
			}
			return fn(tx)
		})
		if !esInterbloqueo(err) {
			break
		}
	}
	if err = traducirUnico(err); err != nil {
		if esDominio(err) {
			return err
		}
		return fmt.Errorf("enlaces: %s: %w", op, err)
	}
	return nil
}

// Crear abre la primera vigencia del vehículo (causa `alta`) desde `ahora`.
// El 400 por vehicle_id inválido gana al 404 y al 409: es validación de entrada
// y se evalúa antes de buscar (interpretación del contrato tracer.53, que no
// ordena el 400 frente a la lista 404 → 409 → reglas).
// Precedencia: 400 (vehicle_id) → 404 vehículo → 409 inactivo → 409 el vehículo
// ya tiene enlace → 409 el vehicle_id ya está enlazado a otro vehículo.
func (r *Repositorio) Crear(ctx context.Context, vehiculoID uuid.UUID, vehicleID string, ahora time.Time) (catclient.EnlaceMotive, error) {
	if err := ValidarVehicleID(vehicleID); err != nil {
		return catclient.EnlaceMotive{}, err
	}
	var creado catclient.EnlaceMotive
	err := r.ejecutar(ctx, "crear", vehiculoID, true, func(tx pgx.Tx) error {
		vigente, err := vigenteDe(ctx, tx, vehiculoID)
		if err != nil {
			return err
		}
		if vigente != nil {
			return ErrVehiculoYaEnlazado
		}
		if en, err := vehicleIDEnUso(ctx, tx, vehicleID); err != nil {
			return err
		} else if en {
			return ErrVehicleIDEnUso
		}
		creado, err = abrir(ctx, r.pub, tx, vehiculoID, vehicleID, ahoraMicro(ahora), CausaAlta)
		return err
	})
	return creado, err
}

// Cambiar cierra la vigencia actual y abre otra con el vehicle_id nuevo (ambas
// con causa `cambio`), con vigente_hasta del cierre IGUAL al vigente_desde de la
// apertura. Si el vehicle_id ya es el vigente, devuelve el enlace actual sin
// crear vigencia ni evento (idempotente). El 400 gana al 404/409 (validación de
// entrada, misma interpretación del contrato que en Crear). Precedencia: 400 → 404 vehículo → 409
// inactivo → 404 sin enlace vigente → 409 vehicle_id enlazado a otro vehículo.
func (r *Repositorio) Cambiar(ctx context.Context, vehiculoID uuid.UUID, vehicleID string, ahora time.Time) (catclient.EnlaceMotive, error) {
	if err := ValidarVehicleID(vehicleID); err != nil {
		return catclient.EnlaceMotive{}, err
	}
	var actual catclient.EnlaceMotive
	err := r.ejecutar(ctx, "cambiar", vehiculoID, true, func(tx pgx.Tx) error {
		vigente, err := vigenteDe(ctx, tx, vehiculoID)
		if err != nil {
			return err
		}
		if vigente == nil {
			return ErrSinEnlace
		}
		if vigente.VehicleId == vehicleID {
			actual = *vigente
			return nil
		}
		if en, err := vehicleIDEnUso(ctx, tx, vehicleID); err != nil {
			return err
		} else if en {
			return ErrVehicleIDEnUso
		}
		corte := instanteDeCierre(ahora, vigente.VigenteDesde)
		if _, err := cerrar(ctx, r.pub, tx, *vigente, corte, CausaCambio); err != nil {
			return err
		}
		actual, err = abrir(ctx, r.pub, tx, vehiculoID, vehicleID, corte, CausaCambio)
		return err
	})
	return actual, err
}

// Quitar cierra la vigencia actual (causa `quitado`) sin borrarla. ErrSinEnlace
// si no hay vigencia abierta; ErrVehiculoNoEncontrado si el vehículo no existe.
func (r *Repositorio) Quitar(ctx context.Context, vehiculoID uuid.UUID, ahora time.Time) error {
	return r.ejecutar(ctx, "quitar", vehiculoID, false, func(tx pgx.Tx) error {
		vigente, err := vigenteDe(ctx, tx, vehiculoID)
		if err != nil {
			return err
		}
		if vigente == nil {
			return ErrSinEnlace
		}
		_, err = cerrar(ctx, r.pub, tx, *vigente, instanteDeCierre(ahora, vigente.VigenteDesde), CausaQuitado)
		return err
	})
}

// CerrarPorBaja cierra el enlace vigente del vehículo con causa `baja_vehiculo`
// y publica el evento, EN LA TX del llamador (la baja del vehículo, DEC-163
// #10). Sin enlace vigente no hace nada. El llamador ya tiene bloqueada la fila
// del vehículo. Reactivar el vehículo no restituye el enlace.
func CerrarPorBaja(ctx context.Context, pub *outbox.Publisher, tx pgx.Tx, vehiculoID uuid.UUID, ahora time.Time) error {
	vigente, err := vigenteDe(ctx, tx, vehiculoID)
	if err != nil || vigente == nil {
		return err
	}
	_, err = cerrar(ctx, pub, tx, *vigente, instanteDeCierre(ahora, vigente.VigenteDesde), CausaBajaVehiculo)
	return err
}

// Obtener devuelve la vigencia abierta (nil si no hay) y las cerradas, de la más
// reciente a la más antigua. ErrVehiculoNoEncontrado si el vehículo no existe.
func (r *Repositorio) Obtener(ctx context.Context, vehiculoID uuid.UUID) (catclient.EnlaceMotiveVehiculo, error) {
	var existe bool
	if err := r.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM catalogos.vehiculo WHERE id = $1)`, vehiculoID).Scan(&existe); err != nil {
		return catclient.EnlaceMotiveVehiculo{}, fmt.Errorf("enlaces: obtener (vehículo): %w", err)
	}
	if !existe {
		return catclient.EnlaceMotiveVehiculo{}, ErrVehiculoNoEncontrado
	}
	rows, err := r.db.Query(ctx, `
		SELECT `+columnas+` FROM catalogos.enlace_motive
		 WHERE vehiculo_id = $1
		 ORDER BY vigente_desde DESC, enlace_id DESC`, vehiculoID)
	if err != nil {
		return catclient.EnlaceMotiveVehiculo{}, fmt.Errorf("enlaces: obtener: %w", err)
	}
	todas, err := escanearFilas(rows)
	if err != nil {
		return catclient.EnlaceMotiveVehiculo{}, err
	}
	out := catclient.EnlaceMotiveVehiculo{VehiculoId: vehiculoID, Historia: []catclient.EnlaceMotive{}}
	for _, e := range todas {
		if e.VigenteHasta == nil {
			v := e
			out.Vigente = &v
			continue
		}
		out.Historia = append(out.Historia, e)
	}
	return out, nil
}

// Listar devuelve una página de vigencias ordenada por enlace_id, con cursor por
// enlace_id. soloVigentes=true (el default del contrato) deja solo las abiertas.
// ErrCursorInvalido si el cursor no es un id.
func (r *Repositorio) Listar(ctx context.Context, cursor *catclient.Cursor, soloVigentes bool) (catclient.PaginaEnlacesMotive, error) {
	desde := ""
	if cursor != nil {
		// Solo la forma canónica 8-4-4-4-12: uuid.Parse también acepta
		// `urn:uuid:…`, llaves y sin guiones, que el `::uuid` de Postgres sí
		// admite a veces o no; se compara contra la forma de salida.
		u, err := uuid.Parse(*cursor)
		if err != nil || u.String() != strings.ToLower(*cursor) {
			return catclient.PaginaEnlacesMotive{}, ErrCursorInvalido
		}
		desde = u.String()
	}
	rows, err := r.db.Query(ctx, `
		SELECT `+columnas+` FROM catalogos.enlace_motive
		 WHERE ($1 = '' OR enlace_id > $1::uuid)
		   AND (NOT $2 OR vigente_hasta IS NULL)
		 ORDER BY enlace_id
		 LIMIT $3`, desde, soloVigentes, pagina+1)
	if err != nil {
		return catclient.PaginaEnlacesMotive{}, fmt.Errorf("enlaces: listar: %w", err)
	}
	items, err := escanearFilas(rows)
	if err != nil {
		return catclient.PaginaEnlacesMotive{}, err
	}
	var siguiente *string
	if len(items) > pagina {
		ultimo := items[pagina-1].Id.String()
		siguiente = &ultimo
		items = items[:pagina]
	}
	return catclient.PaginaEnlacesMotive{Items: items, CursorSiguiente: siguiente}, nil
}
