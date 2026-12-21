# pf-svc-catalogos

Módulo `catalogos` de AI27: el registro maestro de las entidades sobre las que
la operación trabaja —clientes, contratos, SLA, vehículos de AI27 (coche/moto),
custodios y catálogos de tipo—. Es una **hoja del grafo** (`catalogo -> []`):
no llama a `operacion` ni a ningún módulo de dominio. Vive dentro del deployable
`core`.

Estado: implementados sobre el contrato `v0.1.0-tracer.55` (el pin de
`api-client-go` en `go.mod`): `vehiculos` (E5-T1), `custodios` (E5-T2), `tipos`
(E5-T3, catálogos de tipo), `contrato` y `sla` (E5-T4), `clientes` (selector,
lectura por id, por lote, alta y edición de la organización, E8-T19), `gps`
(catálogo de dispositivos, E8-T12), `enlaces` (enlace de vehículos de Motive,
E2-T12, DEC-163) y `parametros` (umbral de frescura de la posición y tiempo de
alerta sin señal, DEC-159, DEC-166). Las entidades se versionan por vigencia (P8) y sus
escrituras dejan el evento en la outbox en la misma transacción (P17).

## Frontera (ADR 31)

`catalogos` es dueño de los **átomos** (vehículo, custodio). **No** es dueño de
la `unidad` (paquete vehículo + custodios), su roster, disponibilidad ni
reserva, que son de `operacion`. La costura: `catalogos` responde *qué es y si
es apto*; `operacion` responde *si está libre y la toma*. No existe aquí una
bandera `disponible`, y en V1 la **aptitud es informativa**: no gatea armar ni
asignar (DEC-055). `patrulla`/`moto` son tipos de unidad derivados del tipo de
vehículo, nunca columna ni recurso aparte.

## Superficie pública

`catalogos.go` expone `New(Pools, Deps)`, `Routes`, `Workers`, `Consultas` y
`Comandos` (00 "Forma de un módulo"). `catalogos` es destino de aristas
síncronas (`operacion`, `reportes`, `bff` en proceso; `mensajeria` siempre por
HTTP), por eso expone `Consultas()` (lectura) y `Comandos()` (escritura
administrativa), ambas tipadas solo con tipos de `pf-pkg-contracts`. Los
handlers HTTP de `Routes` delegan en esos mismos casos de uso (I3).

`Deps` recibe `BusPublisher` (opcional) y `Revocacion` (el puerto a `identidad`
con `ListarRevocadas` y `ObtenerSesion`, DEC-051, con `PresupuestoRevocacion` de
2 s). **`catalogos` no autentica ni autoriza:** `Routes` no monta middleware de
autenticación y el consumidor de `sesion.revocada` (DEC-057/058) sigue
pendiente. Las guardas de rol (por ejemplo, quién fija los umbrales o el enlace
de Motive) las aplica el `bff`.

### Rutas (`/api/v1/...`)

| Grupo | Rutas |
|---|---|
| Vehículos | `GET`/`POST /vehiculos` (`?ids=` por lote), `GET`/`PATCH /vehiculos/{id}` (`?a_fecha=`), `GET /vehiculos/{id}/aptitud` |
| Custodios | `GET`/`POST /custodios` (`?ids=`), `GET`/`PATCH /custodios/{id}` (`?a_fecha=`), `GET /custodios/{id}/aptitud` |
| Clientes | `GET /clientes` (`?ids=` o `?cursor=`, mutuamente excluyentes), `GET`/`PUT`/`PATCH /clientes/{id}` |
| Catálogos de tipo | `GET`/`POST /catalogos-tipo/{tipo}`, `PATCH /catalogos-tipo/{tipo}/{id}` |
| Contratos y SLA | `POST /contratos`, `GET`/`PATCH /contratos/{id}`, `POST /sla`, `GET`/`PATCH /sla/{id}` |
| GPS | `GET /gps` |
| Enlace de Motive | `GET`/`POST`/`PUT`/`DELETE /vehiculos/{id}/enlace-motive`, `GET /enlaces-motive` |
| Parámetros | `GET`/`PUT /parametros/frescura-posicion`, `GET`/`PUT /parametros/alerta-sin-senal` |

### Eventos que publica (outbox, ADR 29)

| Evento | Cuándo |
|---|---|
| `catalogo.actualizado` | Alta o cambio de una entidad de catálogo. `operacion` lo consume para invalidar su caché de aptitud |
| `enlace_motive.cambiado` | Cada apertura y cada cierre de un enlace de Motive. Lo consume `procesamiento` |
| `parametro.cambiado` | Cada cambio de un umbral (E2-T14). Lo consume `procesamiento` |

`Workers()` devuelve, solo si `Deps.BusPublisher` no es `nil`, el relay
`outbox-relay:catalogos` y dos republicadores que siembran
`enlace_motive.cambiado` y `parametro.cambiado` al arrancar. Sin bus, la lista va
vacía y los avisos se quedan en la tabla.

### Parámetros

Los dos umbrales son globales y de valor único. Valores iniciales: frescura de la
posición 300 s (propuesta aceptada por el Lead, no un valor medido) y tiempo de
alerta sin señal 90 s (DEC-170; la migración `0019` sube la fila sembrada en 60 s
solo si nadie la fijó).

## Correr standalone (I5)

`cmd/api` abre el pool del rol `svc_catalogos`, construye el módulo **sin bus**
(`Deps{}`), monta `Routes` y expone `/health` y `/ready` (check `postgres`).
**No aplica migraciones** (hay un `TODO` en `main.go`): aplícalas antes con
`migrations.FS` o con el aplicador de `core`.

```bash
SERVICE_NAME=catalogos HTTP_ADDR=:8080 \
  DATABASE_URL="postgres://svc_catalogos@localhost/ai27?sslmode=disable" \
  go run ./cmd/api
curl localhost:8080/health   # {"status":"ok"}
curl localhost:8080/ready    # {"status":"ok"} | 503
```

Variables: `DATABASE_URL` (obligatoria), `HTTP_ADDR` (`:8080`), `SERVICE_NAME`
(`unknown`) y `OTEL_EXPORTER_URL` (opcional).

Un solo esquema `catalogos`, un solo rol `svc_catalogos`, un solo pool
(00 regla 4). Toda entidad se versiona por vigencia; sin `UPDATE` que pise
historia ni `DELETE` en firme (P8). Las migraciones están en
`migrations/catalogos/` (`0001` a `0019`, embebidas en `migrations.FS`).

## Verificación

```bash
export GOPRIVATE='github.com/AI27-Tech/*'
go build ./...
go vet ./...
go test ./...
go build ./cmd/api
go run github.com/AI27-Tech/pf-pkg-platform-go/tools/arch-test@v0.1.1 .
```

Las pruebas de integración se saltan solas si no hay base. Para correrlas, apunta
`CATALOGOS_TEST_DB` a una base efímera con privilegios para crear el esquema y
los roles, por ejemplo
`CATALOGOS_TEST_DB="postgres://postgres@localhost:5432/postgres" go test -count=1 -p 1 ./...`.
La CI no define esa variable, así que ahí esas pruebas no corren.

## Pendientes de modelado reportados en E5-T2 (no resueltos aquí)

- **Aptitud por cliente:** el contrato declara `cliente_id` obligatorio en
  `GET /custodios/{id}/aptitud` y en `GET /vehiculos/{id}/aptitud`, pero ni el
  custodio ni el vehículo pertenecen a un cliente (la flota es de AI27, DEC-143).
  La implementación acepta el parámetro por conformidad y **no acota** por él; la
  aptitud se evalúa por el átomo mismo (estado y, en vehículos, documentos;
  DEC-055, informativa). Si algún día aplica contrato/SLA del cliente, es decisión
  de Operación/Lead.
- **Documentos del custodio:** a diferencia de vehículo, el custodio no tiene
  tabla de documentos (E5-HU-022 los dejó "Por confirmar"), así que la aptitud
  no evalúa vencimientos. Pendiente de Operación.

## Catálogos de tipo (E5-T3) — pendiente de autorización por rol

Las cinco listas de V1 (`tipos_servicio`, `lineas_transporte`, `tipos_unidad`
—incluye `Patrulla`—, `tipos_custodia`, `zonas_riesgo` como lista sin geometría)
están implementadas en el paquete `tipos` bajo una sola tabla `valor_catalogo`
parametrizada por `tipo`. Lectura por lote y escritura `POST`/`PATCH`;
desactivar es un `PATCH` a `estado: inactivo` que crea una nueva versión sin
romper la historia (P8).

**Pendiente (DEC-047 #1):** sólo los Coordinadores crean líneas de transporte.
En V1 **no** se implementa la autorización por rol (no hay aún mecanismo de rol
de negocio en `catalogos` y el contrato no da gancho por tipo); la escritura no
distingue rol. Queda anotado en `internal/tipos/doc.go` para cuando se resuelva
la autorización por rol en general.

## Diferido a V2 (no se crea)

`ruta` y **geometría** de zonas de riesgo —en V1 entran solo como lista de
valores— (ADR 20, DEC-017); los parámetros **por cliente y tipo de ruta**
(`parametro_operativo`: umbral de `SIN_SEÑAL` y de estadía prolongada; forma
bloqueada por ADR 5, DEC-038); kit de seguridad, retirado de V1 (DEC-047). El
paquete `rutas` solo declara el diferimiento y `parametros` lo menciona. Los dos
umbrales globales de arriba no son `parametro_operativo`.

## Contradicciones reportadas (no resueltas aquí)

- **Consumidores de `catalogo.actualizado`:** `catalogos.md` (g) lista cinco,
  E5-T5 cuatro, y `contracts/events/INVENTARIO.md` solo `operacion`. No afecta al
  productor; debe reconciliarse antes de que otros módulos se suscriban. Dentro de
  `core` solo `operacion` lo consume (CHANGELOG, 2026-11-09).
- **Documentos aún en el modelo viejo** (`catalogos.md` (d)/(e), E5-T1/T3,
  `operacion.md` (f), comentario de `catalogo.proto`): siguen diciendo "unidad"
  donde ADR 31 dice vehículo.
- **LFPDPPP** (ARCO vs retención probatoria de P8 sobre `custodio`): pendiente,
  anotado en el paquete `custodios`.

## Ramas

`pf-cat-m` / `pf-cat-d` / `pf-cat-q`. Se trabaja en `pf-cat-d`.
