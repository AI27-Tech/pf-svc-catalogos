# CHANGELOG

## 2026:12:21 18:00 — README actualizado al estado de `pf-cat-d`

**Para quién:** quien lee o mantiene catalogos. Solo documentación; sin cambio de código, contrato ni comportamiento.

**Resumen:** el README seguía en `tracer.8` con una tabla de brechas de contrato ya cerradas y decía que el módulo verifica tokens y consume `sesion.revocada`, lo cual no está en el código.

**Cambios:**
- Estado y sub-módulos al día (clientes, gps, enlaces de Motive, parámetros) sobre el pin `tracer.55`.
- Tabla de rutas, eventos del outbox (`catalogo.actualizado`, `enlace_motive.cambiado`, `parametro.cambiado`) y workers.
- Aclara que `catalogos` no autentica, que el standalone no aplica migraciones ni cablea bus, y las variables de `cmd/api`.
- Sección de verificación con `CATALOGOS_TEST_DB` y el arch-test de la CI.
- Se retira la tabla C1 a C11 y se corrige el diferido a V2: los dos umbrales globales ya existen; lo diferido son los parámetros por cliente y ruta.

**Archivos modificados:**
- `README.md`
- `CHANGELOG.md`

## 2026:12:10 11:10 — Valor inicial del tiempo de alerta de pérdida de señal: de 60 s a 90 s (DEC-170)

**Para quién:** `pf-svc-procesamiento` (consumidor de `parametro.cambiado`) y `pf-svc-core` (su comentario del adaptador dice 60 s). Para quien mantiene el servicio: una migración aditiva.

**Resumen:** la medición de polling a 15 s (`docs/investigacion/motive-medicion-polling-15s.md`) mostró que 60 s produce una falsa alerta de cada tres. El Lead decidió subir el valor inicial a 90 s (DEC-170).

**Comportamiento:**
- **Migración `0019`** (0017 es inmutable): `UPDATE ... WHERE version = 1 AND umbral_segundos = 60`. Solo cambia el parámetro que nadie fijó; un valor puesto por PUT (45, o incluso 60) no se toca. Idempotente: tras el primer cambio `version = 2`.
- **Cuenta como un cambio real:** sube `version` y `actualizado_en` (`greatest(now(), anterior + 1 µs)`, como el PUT). Al arrancar, `republicar-parametros:catalogos` publica `parametro.cambiado` con 90 y ese `cambiado_en`, posterior al de cualquier consumidor que rija con 60. La migración no escribe en la outbox; la propaga la republicación.
- **Efecto:** `GET /api/v1/parametros/alerta-sin-senal` sin fijar devuelve 90. Una base nueva también republica 90 al primer arranque (0017 siembra 60 y 0019 lo sube).
- **Consumidor:** `procesamiento` (PR #49, `fix/sin-senal-edad-al-sondeo-y-90s`) ya sube su `AlertaSinSenalInicial` a 90 s, así que el arranque sin evento y el valor de catalogos coinciden. Son dos constantes separadas: si una cambia sin la otra, el consumidor sin evento diverge.
- **Orden de despliegue:** 1) `procesamiento` #49; 2) migrar catalogos (`0019`); 3) reiniciar catalogos. Sin el reinicio, `GET` ya dice 90 pero la republicación no corre y no sale el evento `parametro.cambiado`; un `procesamiento` con 60 divergiría hasta el reinicio.

**Cambios:**
- `migrations/catalogos/0019_umbral_alerta_sin_senal_90s.sql`.
- `parametro_cambiado_integration_test.go`: GET inicial 90, republicación con dos parámetros y `TestMigracion0019UmbralAlerta90s` (sube la semilla, no pisa 45 ni un 60 fijado, idempotente, evento con 90 y `cambiado_en` posterior).
- Comentarios de `catalogos.go` y `internal/parametros/umbral.go`.

**Verificado:** `gofmt -l .` vacío, `go vet ./...`, `arch-test@v0.1.1` OK, `go test -count=1 -p 1 ./...` con Postgres 18 efímero en verde. Mutaciones que hacen fallar la prueba nueva: quitar el `WHERE` (reescribe siempre) y condicionar solo por `umbral_segundos = 60` (pisa un 60 fijado).

## 2026:12:07 16:16 — Tiempo de alerta de pérdida de señal y evento `parametro.cambiado` (tracer.55, E2-T14, DEC-166)

**Para quién:** `pf-svc-core` (sube el pin y adapta el puerto en proceso con `ObtenerUmbralAlertaSinSenal` y `FijarUmbralAlertaSinSenal`), `pf-svc-bff` (guarda de rol `administrador` y `coordinador`, reenvío) y `pf-svc-procesamiento` (consumidor durable de `parametro.cambiado`). Para quien mantiene el servicio: dos migraciones aditivas, dos rutas, un evento y un worker.

**Resumen:** implementa `obtenerUmbralAlertaSinSenal` y `fijarUmbralAlertaSinSenal` de `catalogos.yaml` `v0.1.0-tracer.55` y publica `parametro.cambiado` para `frescura_posicion` y `alerta_sin_senal`.

**Comportamiento:**
- **Parámetro `alerta_sin_senal`:** `GET|PUT /api/v1/parametros/alerta-sin-senal`, fila única con valor inicial 60 s, misma forma y validación que el umbral de frescura: 400 si el valor es menor que 1, mayor que 2147483647 (int32 del evento), no entero o el cuerpo es inválido. La guarda de rol no está aquí: la aplica el `bff`.
- **`parametro.cambiado`:** cada PUT exitoso de cualquiera de los dos parámetros lo escribe en la outbox en la MISMA tx (P17), con `nombre` como agregado y `valor_segundos`, `cambiado_en`; versión 1, sensibilidad amplia. Los dos PUT siguen emitiendo también `catalogo.actualizado` (entidad `parametro`; el id nuevo es `alerta-sin-senal`).
- **`cambiado_en` estrictamente creciente por nombre:** `actualizado_en = greatest(now(), anterior + 1 µs)`. Es el mismo instante que guarda la fila, así que la republicación lleva el original.
- **Republicación al arrancar:** worker `republicar-parametros:catalogos` (tercero de `Workers()`, solo con `BusPublisher`). Publica el valor vigente de cada parámetro fijado alguna vez (`version > 1`) con su `cambiado_en` ORIGINAL; `ocurrido_en` del sobre sí es el instante de republicar. Un parámetro nunca fijado no se republica (rige el valor inicial del consumidor). Es repetible: un advisory lock serializa réplicas y no se apila un aviso mientras el mismo siga pendiente en la outbox. Reusa el ciclo de reintento y `Ready` del republicador de enlaces (`enlaces.NewRepublicadorDe`). `shortcut:` «fijado» es `version > 1`; una fila borrada a mano y reinsertada por el upsert quedaría sin republicar, y se sube a una columna `fijado` si ocurre.
- **Despliegue (nota del contrato):** el fanout y `procesamiento` deben aceptar `parametro.cambiado` antes de reiniciar este servicio; al reiniciar republica el valor vigente.

**Cambios:**
- `migrations/catalogos/0017_umbral_alerta_sin_senal.sql` y `0018_umbral_alerta_sin_senal_grants.sql` (SELECT, INSERT, UPDATE; sin DELETE). Idempotentes.
- `internal/parametros/`: `umbral.go` generalizado por parámetro (`ObtenerAlerta`, `FijarAlerta`, publicación de `parametro.cambiado`), `republicacion.go` (`Republicar`).
- `internal/enlaces/republicacion.go`: `NewRepublicadorDe` para reusar el worker.
- `catalogos.go`: rutas, `ConsultasAPI.ObtenerUmbralAlertaSinSenal`, `ComandosAPI.FijarUmbralAlertaSinSenal` y el tercer worker (I3: misma semántica por HTTP y en proceso).
- `go.mod`/`go.sum`: `api-client-go` de `tracer.53` a `tracer.55`. `go build ./...` inmediato (§8): sin renombres de enum.
- Pruebas: `parametro_cambiado_integration_test.go` (semilla, 400, eventos validados contra `ParametroCambiado` con `protojson`, monotonía incluso con el reloj atrasado, frescura publica el evento, republicación con `cambiado_en` original, sin apilar, parámetro sin fijar), `internal/parametros/umbral_test.go`, `migrations/grants_integration_test.go` (grants y reaplicación de la tabla nueva) y `consultas_integration_test.go` (tres workers).

**Verificado:** `gofmt -l .` vacío, `go vet ./...`, `go build ./...` y `./cmd/api`, `arch-test@v0.1.1` OK. `go test -count=1 -p 1 ./...` en verde con `CATALOGOS_TEST_DB` contra un Postgres 18 efímero, y las pruebas nuevas con `-race`. Mutaciones que hacen fallar su prueba: `actualizado_en = now()` sin monotonía y republicar con `cambiado_en` = ahora.

## 2026:12:04 16:50 — Enlace de vehículos de Motive (tracer.53, E2-T12, DEC-163)

**Para quién:** `pf-svc-bff` (guarda de rol: `administrador`, `coordinador` y `jefe_operativo`; arma «sin enlazar» y las sugerencias), `pf-svc-procesamiento` (consumidor durable de `enlace_motive.cambiado`) y `pf-svc-core`, que debe subir su pin y adaptar el puerto en proceso con los cinco métodos nuevos. Para quien mantiene el servicio: dos migraciones aditivas, cinco rutas, un evento nuevo y un worker nuevo.

**Resumen:** implementa `obtenerEnlaceMotiveVehiculo`, `crearEnlaceMotive`, `cambiarEnlaceMotive`, `quitarEnlaceMotive` y `listarEnlacesMotive` de `catalogos.yaml` `v0.1.0-tracer.53`, y publica `enlace_motive.cambiado`. El contrato no cambia.

**Comportamiento:**
- **Tabla versionada por vigencia (P8):** `catalogos.enlace_motive`, una fila por vigencia con `enlace_id` propio. Cambiar o quitar cierra la fila (`vigente_hasta` y `causa_cierre`), nunca se borra. Intervalo `[vigente_desde, vigente_hasta)`: la base exige `vigente_hasta > vigente_desde` y que `vigente_hasta` y `causa_cierre` vayan juntos o ambos nulos. A lo más un enlace vigente por `vehiculo_id` y a lo más uno por (`fuente`, `vehicle_id`): índices únicos parciales sobre la fila vigente.
- **Precedencia de errores (crear y cambiar):** 400 `vehicle_id` (vacío, UTF-8 inválido, o con cualquier espacio, incluidos NBSP, U+2003, U+3000, U+FEFF y NUL) → 404 vehículo → 409 vehículo inactivo → reglas del enlace. Crear: 409 si el vehículo ya tiene enlace o si el `vehicle_id` está enlazado a otro vehículo. Cambiar: 404 si no hay enlace vigente y 409 si el `vehicle_id` nuevo es de otro vehículo. El 400 va antes que el 404 y el 409: es validación de entrada y se evalúa antes de buscar. Es una interpretación del contrato `tracer.53`, que no ordena el 400 frente a la lista 404 → 409 → reglas; el contrato no cambia. Quitar: 404 si el vehículo no existe o no tiene enlace vigente (un inactivo ya no lo tiene), 204 si cierra. Obtener: 404 si el vehículo no existe; sin enlace es 200 con `vigente` null e `historia` `[]`.
- **PUT:** si el `vehicle_id` ya es el vigente responde 200 con el enlace actual, sin vigencia ni evento. Si cambia, cierra y abre en la misma tx y el `vigente_hasta` del cerrado es IGUAL al `vigente_desde` del nuevo (un solo instante, en la base, en los eventos y en la respuesta). Si el reloj no avanza respecto de la apertura, el cierre se corre 1 µs para que el intervalo no quede vacío.
- **Concurrencia:** cada operación bloquea la fila vigente del vehículo (`FOR UPDATE`), la misma que bloquea `actualizarVehiculo`, así que alta, cambio, quitar y baja se serializan; los índices únicos son la red final y una violación 23505 se traduce al 409 que corresponde. Si una versión nueva del vehículo sale mientras se espera el lock, se reintenta hasta 3 veces antes de dar 404, y una tx abortada por interbloqueo (40P01) se reintenta hasta 3 veces. `shortcut:` el orden de locks no debería producir ciclos; si el interbloqueo persiste tras los reintentos sale 500, y se sube a 409 si se observa. `shortcut:` `vigente_desde` y `vigente_hasta` salen del reloj de la aplicación; réplicas con relojes desfasados pueden traslapar unos milisegundos una vigencia con el cierre previo, y se pasa a `now()` de la base si se observa.
- **Listar:** orden y cursor por `enlace_id` (solo la forma canónica 8-4-4-4-12 en hex; `urn:uuid:…`, llaves o sin guiones dan 400); `solo_vigentes=true` por defecto; `solo_vigentes` distinto de `true`/`false` o cursor que no es id: 400. Páginas de 50.
- **Eventos (P17):** cada apertura y cada cierre escribe `enlace_motive.cambiado` en la outbox, en la MISMA tx, con la fila completa (`enlace_id` como agregado y clave de orden, `vigente_hasta` omitido mientras está abierta, `causa` y `cambiado_en` en RFC 3339). `version` del sobre es 1 (la del registro de tipos), sensibilidad amplia. Causas: `alta`, `cambio` (cierre y apertura del PUT), `quitado`, `baja_vehiculo`, `republicacion`. `cambiado_en` es el instante de esa fila: el `vigente_desde` en una apertura y el `vigente_hasta` en un cierre. No emite `catalogo.actualizado`.
- **Baja del vehículo (DEC-163 #10):** `actualizarVehiculo` con `estado` `inactiva` cierra el enlace vigente con `causa_cierre` `baja_vehiculo` y publica el evento en la misma tx de la nueva versión del vehículo, con el mismo instante. Sin enlace no hace nada. Reactivar NO restituye el enlace: una persona lo vuelve a crear.
- **Republicación del estado inicial:** worker `republicar-enlaces:catalogos`. Al arrancar publica `enlace_motive.cambiado` con `causa` `republicacion` por cada vigencia ABIERTA, con `cambiado_en` = `vigente_desde` original (nunca now(); `ocurrido_en` del sobre sí es el instante de republicar). No republica vigencias cerradas. Se dispara al arrancar el worker: `New` lo crea solo si hay `Deps.BusPublisher` (igual que el relay) y `Workers()` devuelve `[relay, republicador]`; la raíz ya arranca todo lo que devuelve `Workers()`, así que `core` no cambia. Reintenta con espera creciente (1 s a 30 s) hasta lograrlo; su `Ready` falla hasta que termina, de modo que el servicio no se declara listo sin haber sembrado. **Es repetible:** el consumidor es idempotente por (`enlace_id`, `cambiado_en`) y los pares no cambian entre arranques; además un advisory lock serializa dos réplicas que arrancan juntas y no se apila un aviso mientras el mismo siga pendiente en la outbox (un reinicio en bucle no la llena). Una vez drenado al bus, un arranque nuevo vuelve a publicar los mismos pares. **Carrera con un cierre:** la republicación lee las vigencias abiertas sin bloquearlas, así que una republicación concurrente con un cierre puede dejar un aviso `republicacion` con `cambiado_en` anterior al cierre, escrito en la outbox después de él. El consumidor lo descarta por (`enlace_id`, `cambiado_en` más reciente), como ya manda el contrato: el cierre siempre lleva `cambiado_en` mayor que el `vigente_desde` que lleva la republicación.
- La guarda de rol no está aquí: la aplica el `bff`.

**Cambios:**
- `migrations/catalogos/0015_enlace_motive.sql` (tabla, dos índices únicos parciales, índice de historia) y `0016_enlace_motive_grants.sql` (SELECT, INSERT y UPDATE solo de `vigente_hasta` y `causa_cierre`; sin DELETE; acotado a su tabla). Idempotentes; los grants van aparte porque `0002` revoca y cada archivo de grants posterior vuelve a otorgar.
- `internal/enlaces/` (nuevo): `Repositorio` (`Crear`, `Cambiar`, `Quitar`, `CerrarPorBaja`, `Obtener`, `Listar`, `Republicar`), `Republicador` (worker), `ValidarVehicleID`.
- `internal/vehiculos/vehiculos.go`: `Actualizar` llama a `enlaces.CerrarPorBaja` en su tx cuando el estado nuevo es `inactiva`.
- `catalogos.go`: rutas `GET|POST|PUT|DELETE /api/v1/vehiculos/{id}/enlace-motive` y `GET /api/v1/enlaces-motive`; `ConsultasAPI.ObtenerEnlaceMotiveVehiculo` y `ListarEnlacesMotive`; `ComandosAPI.CrearEnlaceMotive`, `CambiarEnlaceMotive` y `QuitarEnlaceMotive`. Misma semántica por HTTP y en proceso (I3).
- `go.mod`/`go.sum`: `api-client-go` de `tracer.52` a `tracer.53`. `go build ./...` inmediato (§8): sin renombres de enum. `google.golang.org/protobuf` pasa de indirecta a directa (misma versión) porque las pruebas validan el payload contra `EnlaceMotiveCambiado` con `protojson`.
- Pruebas: `internal/enlaces/enlaces_test.go` (validación de `vehicle_id`, intervalo no vacío), `enlace_motive_integration_test.go` (ciclo crear/cambiar/quitar con eventos y payload contra el `.proto`, las dos restricciones únicas por HTTP y en la base, precedencia 400/404/409 y fachada, baja y reactivar, ocho altas simultáneas, alta contra baja simultáneas, listar con cursor), `enlace_motive_republicacion_integration_test.go` y `migrations/grants_integration_test.go` (grants del enlace y `TestMigracionesReaplicables`: `migrate.Aplicar` dos veces dentro de una tx abierta a mano, sin perder datos ni grants; NO ejercita la transacción única ni el lock de `migrate.Aplicar` de platform-go v0.1.13, porque este repo fija v0.1.9; en producción manda el pin de `core`). Pruebas añadidas tras la revisión: cursor no canónico (400), reintento acotado de `bloquearVehiculo` y de interbloqueo, Cambiar/Quitar contra la baja simultánea y cierre posterior a la republicación. `consultas_integration_test.go`: con bus, `Workers()` ahora trae dos workers.

**Pendiente en otros repos:** `pf-svc-core` sube el pin y adapta `bff` -> `catalogos` con los cinco métodos; `pf-svc-bff` agrega la guarda de rol y las rutas; `pf-svc-procesamiento` consume el evento.

**Verificado:** `gofmt -l .` vacío, `go vet ./...`, `go build ./...`, `go build ./cmd/api` y `arch-test@v0.1.1` (la de la CI; también `@v0.1.12`) limpios. `go test -count=1 -p 1 ./...` en verde sin `CATALOGOS_TEST_DB` y con él contra un Postgres 18 efímero propio, sin pruebas saltadas; las pruebas nuevas también con `-race`. Cada regla se probó con una mutación que hace fallar su prueba: sin cierre por baja, `cambiado_en` con now(), sin dedupe de pendientes, sin chequeo de inactivo, `vigente_hasta` distinto de `vigente_desde` en el PUT, sin idempotencia del PUT, sin filtro `solo_vigentes`.

**Archivos modificados:**
- `migrations/catalogos/0015_enlace_motive.sql`, `migrations/catalogos/0016_enlace_motive_grants.sql`, `internal/enlaces/doc.go`, `internal/enlaces/enlaces.go`, `internal/enlaces/republicacion.go`, `internal/enlaces/enlaces_test.go`, `internal/vehiculos/vehiculos.go`, `catalogos.go`, `enlace_motive_integration_test.go`, `enlace_motive_republicacion_integration_test.go`, `consultas_integration_test.go`, `migrations/grants_integration_test.go`, `go.mod`, `go.sum`
- `CHANGELOG.md`

## 2026:12:03 16:21 — Umbral de frescura de la posición GPS (tracer.52, DEC-159 #16.12)

**Para quién:** el `bff`, que lee el umbral para marcar una posición `stale` y lo fija desde el panel (guarda de rol del bff: `administrador` y `coordinador`), y `pf-svc-core`, que debe subir su pin y adaptar el puerto en proceso. Para quien mantiene el servicio: una migración aditiva, dos rutas y dos métodos de fachada.

**Resumen:** implementa `obtenerUmbralFrescura` (`GET /api/v1/parametros/frescura-posicion`) y `fijarUmbralFrescura` (`PUT`) de `catalogos.yaml` `v0.1.0-tracer.52`.

**Comportamiento:**
- `GET` devuelve `UmbralFrescura` (`umbral_segundos`, `actualizado_en`). El valor inicial es 300 s, sembrado por la migración con `ON CONFLICT DO NOTHING`.
- `PUT` exige `umbral_segundos` entero entre 1 y 2147483647; 0, negativos, mayor que 2147483647, ausente, decimal, texto o JSON inválido dan 400 `validacion` sin cambiar nada. El tope es el límite de la columna `INTEGER` (límite de tipo, no regla de negocio); sin él Postgres daba 500. Guarda, emite `catalogo.actualizado` (`entidad` `parametro`, `entidad_id` `frescura-posicion`, versión creciente) en la misma tx (P17) y devuelve el valor nuevo. El contrato no declara máximo; el tope de tipo es solo de implementación.
- Sin guarda de rol en este servicio (la aplica el bff, como en vehículos).
- **Sin versionado por vigencia (P8), a propósito:** es un parámetro global de valor único, el contrato no expone versión ni `a_fecha` y la posición se evalúa contra el umbral de ahora. La historia de cambios queda en los eventos de la outbox. Una fila única (PK booleana con CHECK).

**Cambios:**
- `migrations/catalogos/0013_umbral_frescura.sql` (tabla `catalogos.umbral_frescura` y semilla) y `0014_umbral_frescura_grants.sql` (SELECT, INSERT, UPDATE a `svc_catalogos`; sin DELETE). Idempotentes.
- `internal/parametros/umbral.go`: `Repositorio.Obtener` y `Fijar`, `ErrUmbralInvalido`.
- `catalogos.go`: `ConsultasAPI.ObtenerUmbralFrescura`, `ComandosAPI.FijarUmbralFrescura` y las dos rutas. Misma semántica por HTTP y en proceso (I3).
- `go.mod`/`go.sum`: `api-client-go` de `tracer.40` a `tracer.52`. `go build ./...` inmediato (§8): sin renombrados de enum.
- Pruebas: `internal/parametros/umbral_test.go` (validación), `umbral_frescura_integration_test.go` (semilla 300, PUT, 400s incluido 2147483648 sin cambiar el valor, dos PUT concurrentes con versiones consecutivas, evento y versión, fachada, migración reaplicada sin pisar el valor) y `migrations/grants_integration_test.go` (lee y reemplaza sí; DELETE no).

**Pendiente en otros repos:** `pf-svc-core` sube el pin de `api-client-go` y adapta `bff` -> `catalogos` en proceso (`internal/adapters/bff_catalogos.go`) con los dos métodos nuevos.

**Verificado:** `gofmt -l .` vacío, `go vet ./...`, `go build ./...`, `go build ./cmd/api` y `arch-test@v0.1.1` (también `@v0.1.12`) limpios; la CI no necesita subir de versión. `go test -count=1 -p 1 ./...` en verde contra un Postgres efímero propio (`CATALOGOS_TEST_DB`), sin pruebas saltadas.

**Archivos modificados:**
- `migrations/catalogos/0013_umbral_frescura.sql`, `migrations/catalogos/0014_umbral_frescura_grants.sql`, `internal/parametros/umbral.go`, `internal/parametros/doc.go`, `internal/parametros/umbral_test.go`, `catalogos.go`, `umbral_frescura_integration_test.go`, `migrations/grants_integration_test.go`, `go.mod`, `go.sum`
- `CHANGELOG.md`

## 2026:11:10 13:42 — Alta y edición de la organización cliente (tracer.40, E8-T19)

**Para quién:** el `bff`, que orquesta el alta de una organización en `catalogos` y en `identidad` con el mismo id (DEC-144 #2), y `pf-svc-core`, que cablea la fachada en proceso. Hasta hoy `catalogos.cliente` solo se llenaba por SQL y no guardaba contacto. Para quien mantiene el servicio: una migración aditiva, dos rutas nuevas y el pin de contratos en `tracer.40`.

**Resumen:** implementa `crearCliente` (`PUT /api/v1/clientes/{id}`) y `actualizarCliente` (`PATCH /api/v1/clientes/{id}`) de `catalogos.yaml` `v0.1.0-tracer.40`. `Cliente` devuelve `correo` y `telefono` cuando existen.

**Comportamiento:**
- `PUT` crea el cliente `activo` con el id de la ruta y emite `catalogo.actualizado` (`entidad` `cliente`, versión 1) en la misma tx (P17): 201. Si el id ya existe, en cualquier versión, no lo modifica ni emite evento: 200 con el cliente guardado. Dos altas simultáneas con el mismo id dejan un solo cliente y un solo evento (`ON CONFLICT DO NOTHING` sobre la PK).
- Nombre, correo y teléfono son obligatorios y no vacíos; el correo debe contener `@` (DEC-139 #2). Si no, 400 `validacion`. Un id que no es uuid también es 400.
- `PATCH` crea una versión nueva con los campos presentes y cierra la anterior (P8), y emite `catalogo.actualizado` con la versión nueva. Igual que vehículos y custodios, un PATCH sin cambio efectivo también versiona. `estado` acepta `activo` e `inactivo`; reactivar no se bloquea aquí, porque la terminalidad la aplica el `bff` (DEC-139 #4). Cliente inexistente: 404.
- `obtenerCliente` y `listarClientes` devuelven `correo` y `telefono`; un cliente previo a tracer.40 los omite.
- `listarClientes` con `ids` es la lectura por lote (C4), con el mismo código que vehículos y custodios: versión vigente, los ids sin versión vigente se omiten, `cursor_siguiente` null, con contacto. Incluye clientes inactivos (el bff y mensajeria componen nombres de organizaciones que ya existen; el selector sin `ids` sigue solo con activos). `ids` + `cursor` o un id que no es uuid: 400 `validacion`. Nuevo `ConsultasAPI.ListarClientesPorLote`; sin límite de tamaño, igual que los otros lotes.

**Cambios:**
- `migrations/catalogos/0012_cliente_contacto.sql` (nuevo): `correo` y `telefono` TEXT nulos en `catalogos.cliente`. Sin grants nuevos: los de 0002 son de tabla para SELECT/INSERT y el UPDATE sigue limitado a `vigente_hasta`.
- `internal/clientes/cliente.go`: `RepositorioCliente.Crear`, `Actualizar`, `ErrClienteInvalido` y la validación; el repositorio recibe `ComandosCliente` (con `Begin`) y publica en la outbox; lecturas con contacto.
- `catalogos.go`: `ComandosAPI.CrearCliente` y `ActualizarCliente`, rutas `PUT` y `PATCH /api/v1/clientes/{id}`.
- `go.mod`/`go.sum`: `api-client-go` de `tracer.37` a `tracer.40`. Por git-workflow §8, `catclient.Activo` pasa a `ValorCatalogoEntradaEstadoActivo` en `internal/tipos/tipos_integracion_test.go` y `consultas_integration_test.go`.
- Pruebas (`clientes_integration_test.go`, nuevo): alta 201 y repetida 200 sin cambios, carrera de 8 altas, validación (correo sin `@`, campos vacíos o ausentes, id inválido), PATCH que versiona y emite, desactivar, lectura con contacto. `grants_integration_test.go` comprueba que `correo` no se reescribe en una versión.

**Verificado:** `gofmt`, `go vet ./...`, `go build ./...`, `go build ./cmd/api` y `arch-test@v0.1.1` limpios. `go test -count=1 -p 1 ./...` en verde contra Postgres real (`CATALOGOS_TEST_DB`, sin pruebas saltadas). Cada prueba nueva falla al quitar su regla (mutaciones: sin `ON CONFLICT`, sin regla `@`, sin vacíos, sin evento en PATCH, sin cierre de vigencia, sin contacto en la lectura, siempre 200).

**Archivos modificados:**
- `migrations/catalogos/0012_cliente_contacto.sql`, `internal/clientes/cliente.go`, `internal/clientes/doc.go`, `internal/clientes/cliente_integracion_test.go`, `catalogos.go`, `clientes_integration_test.go`, `consultas_integration_test.go`, `internal/tipos/tipos_integracion_test.go`, `migrations/grants_integration_test.go`, `go.mod`, `go.sum`
- `CHANGELOG.md`

## 2026:11:09 16:40 — El relay de outbox publica `catalogo.actualizado` (DT-22)

**Para quién:** `pf-svc-core`, y a través del bus `operacion`. Cada alta o cambio de catálogo dejaba `catalogo.actualizado` en `catalogos.outbox`, pero nadie lo publicaba: `Workers()` devolvía una lista vacía. Por eso la caché de aptitud de operacion no se invalidaba con el cambio, sino al vencer su TTL de 30 s, y la tabla crecía sin drenarse. (mensajeria también consume el evento en standalone; dentro de core no tiene arista a catalogos en V1.) Para quien mantiene el servicio: sin migración; la raíz debe pasar el bus.

**Resumen:** `catalogos.Deps` recibe `BusPublisher`. Con él, `New` arma el relay `outbox-relay:catalogos` (el mismo `outbox.NewRelay` de identidad) y `Workers()` lo devuelve. Sin él, nada cambia: no hay workers y el arranque standalone sigue igual.

**Cambios:**
- `catalogos.go`: campo `Deps.BusPublisher`, relay construido en `New`, `Workers()` lo devuelve. El consumidor de `sesion.revocada` sigue pendiente.
- `consultas_integration_test.go`: `TestRelayPublicaCatalogoActualizado` (alta de vehículo → un `catalogo.actualizado` con el id del vehículo en el bus y cero filas pendientes; sin bus, cero workers). `moduloConDeps` permite pasar `Deps`.

**Verificado:** `gofmt`, `go vet ./...`, `go build ./...`, `go build ./cmd/api` y `arch-test@v0.1.1` limpios. `go test -count=1 -p 1 ./...` en verde contra Postgres real (`CATALOGOS_TEST_DB`, sin pruebas saltadas).

**Archivos modificados:**
- `catalogos.go`, `consultas_integration_test.go`
- `CHANGELOG.md`

## 2026:11:09 12:33 — La flota es de AI27, no de un cliente (DEC-143)

**Para quién:** `operacion`, el `bff` y `pf-svc-core`. La aptitud de un vehículo respondía 404 cuando el viaje era de un cliente distinto al que se capturó en el alta, así que la patrulla P-101 de la demo solo resultaba apta para "Transportes Demo SA". Ahora un vehículo activo con documentos vigentes es apto para el viaje de cualquier cliente. Para quien mantiene el servicio: una migración aditiva y el alta deja de leer `cliente_id`.

**Resumen:** el vehículo deja de pertenecer a un cliente, igual que el custodio. El alta ignora `cliente_id` del cuerpo y guarda NULL; la aptitud se evalúa por el vehículo mismo (estado y documentos, DEC-055).

**Comportamiento:**
- `POST /api/v1/vehiculos` acepta el cuerpo con o sin `cliente_id` y lo ignora: la fila queda con `cliente_id` NULL. Antes, un cuerpo sin `cliente_id` guardaba el UUID cero.
- `PATCH /api/v1/vehiculos/{id}` hereda el `cliente_id` de la versión anterior tal cual: NULL sigue NULL y el de una fila anterior a DEC-143 se conserva.
- `GET /api/v1/vehiculos/{id}/aptitud?cliente_id=…` ya no filtra por cliente. El parámetro sigue siendo obligatorio por contrato pero hoy no acota; queda para evaluar contrato/SLA del cliente si aplica. Vehículo inexistente: 404 (`NoEncontrado`), igual que antes.
- Ningún evento ni payload del contrato lleva el `cliente_id` del vehículo; el schema `Vehiculo` tampoco.

**Cambios:**
- `migrations/catalogos/0011_vehiculo_sin_cliente.sql` (nuevo): `cliente_id` admite NULL. Idempotente. No borra la columna, su índice ni los datos.
- `internal/vehiculos/vehiculos.go`: `Crear` pierde el parámetro `clienteID` y ya no inserta `cliente_id`; `Actualizar` lo lee como `*uuid.UUID` para heredar NULL; `Aptitud` quita `AND cliente_id = $2` y documenta por qué conserva el parámetro.
- `catalogos.go`: `CrearVehiculo` ya no lee `VehiculoEntrada.ClienteId`, así que el bump a `tracer.39` (`ClienteId` pasa a `*Id`) no toca código. Comentarios de aptitud alineados.
- `internal/vehiculos/doc.go`: la aptitud ya no se describe como evaluada contra el cliente.
- Pruebas: `TestCrearVehiculo_FlotaSinCliente`, `TestActualizarVehiculo_ConservaCliente` y `TestAptitudVehiculo_SinPertenencia` (activo apto para dos clientes, inactivo no apto para ninguno, inexistente `NoEncontrado`). Las tres fallan sin el cambio. Los fixtures de `vehiculos_integracion_test.go` dejan de pasar `ClienteId`.

**Verificado:** `gofmt`, `go vet ./...`, `go build ./...`, `go build ./cmd/api` y `arch-test@v0.1.1` limpios. `go test -count=1 -p 1 ./...` en verde contra Postgres real (`CATALOGOS_TEST_DB`, sin pruebas saltadas). `0011` aplicada dos veces seguidas sin error.

**Archivos modificados:**
- `migrations/catalogos/0011_vehiculo_sin_cliente.sql`, `internal/vehiculos/vehiculos.go`, `internal/vehiculos/doc.go`, `internal/vehiculos/vehiculos_integracion_test.go`, `catalogos.go`, `consultas_integration_test.go`
- `CHANGELOG.md`

## 2026:11:04 17:47 — `obtenerCliente` deja de ser scaffold (detalle de emergencia de Reacción)

**Para quién:** el `bff` y `pf-svc-core`. En el recorrido de demo sobre core, `GET /api/v1/panel/emergencias/{eid}` respondía 502 `roto`: el `bff` compone `viaje.cliente_nombre` con `ConsultasAPI.ObtenerCliente`, que seguía devolviendo `errNoImplementado`. Para quien mantiene el servicio: una lectura nueva sobre `catalogos.cliente`, sin migración.

**Resumen:** implementa `obtenerCliente` por fachada y monta `GET /api/v1/clientes/{id}` (el adaptador HTTP del `bff` lo usa cuando catalogos no está co-ubicado). Devuelve la versión vigente del cliente, `activo` o `inactivo`, con `contrato_vigente_id` resuelto.

**Comportamiento:**
- Un cliente inactivo se devuelve: sigue siendo el cliente de su viaje. El filtro a activos es solo del selector (`listarClientes`, DEC-101 #1).
- `contrato_vigente_id` es el contrato vigente del cliente, o `null` si no tiene. El índice `un_contrato_vigente_por_cliente` garantiza a lo más uno. El listado sigue devolviéndolo `null`, sin cambio.
- Id inexistente: 404 (`NoEncontrado`). Id que no es uuid: 400 (`Validacion`).
- `ObtenerVehiculo` y `ObtenerCustodio`, los otros dos que compone el detalle, ya estaban implementados. Ya no queda ningún método en scaffold; se borra `errNoImplementado`.

**Cambios:**
- `internal/clientes/cliente.go`: `RepositorioCliente.Obtener` y `ErrClienteNoEncontrado`.
- `catalogos.go`: `consultas.ObtenerCliente` traduce no encontrado a `NoEncontrado`; ruta `GET /api/v1/clientes/{id}`; comentarios de scaffold actualizados.
- `ports.go`: se elimina `errNoImplementado` (sin usos).
- Pruebas: `TestConsultasObtenerCliente` (versión vigente `Transportes Norte` con contrato `…a1` sobre una versión cerrada; `Fletes Baja` inactivo sin contrato; inexistente `NoEncontrado`; por HTTP 200, 200, 404 y 400).

**Archivos modificados:**
- `internal/clientes/cliente.go`, `catalogos.go`, `ports.go`, `consultas_integration_test.go`
- `CHANGELOG.md`

## 2026:11:04 16:51 — Catálogo de GPS: `listarGps` (E8-T12, DEC-104 #5, `tracer.37`)

**Para quién:** el `bff` y `pf-svc-core`. El selector de GPS de la ficha técnica (E8-T12) corría contra un mock porque el catálogo de GPS no existía. Para quien mantiene el servicio: una tabla nueva, de solo lectura.

**Resumen:** monta `listarGps` (`GET /api/v1/gps`) y lo agrega a `ConsultasAPI`. Devuelve `PaginaGps`: dispositivos `{id, identificador, activo}`, **solo los activos** (el filtro es del servidor, DEC-104 #5), ordenados por `id`, 50 por página con cursor (el `id` del último, como `listarClientes`).

**Comportamiento:**
- Un dispositivo inactivo no aparece en el selector, pero su fila no se borra: la ficha que ya lo referencia conserva el `id`.
- Cursor que no es un `id`: 400 (`Validacion`), por fachada y HTTP.
- Sin guarda de rol en `catalogos`, igual que el resto de sus rutas: la aplica el `bff`.

**Cambios:**
- `go.mod`/`go.sum`: `api-client-go` `v0.1.0-tracer.8` → `v0.1.0-tracer.37` (commit aparte). Compila sin renombrar constantes.
- `migrations/catalogos/0009_gps.sql` (nuevo): tabla `catalogos.gps (id, identificador, activo, creado_en)` e índice parcial de activos. Idempotente. Tabla plana sin versionado por vigencia porque en V1 no hay escritura por API; comentario `shortcut` con el criterio para versionarla.
- `migrations/catalogos/0010_gps_grants.sql` (nuevo): `GRANT SELECT` a `svc_catalogos`, nada más.
- `internal/gps/gps.go` (nuevo): `Repositorio.Listar`.
- `catalogos.go`: ruta `GET /api/v1/gps`, campo `gps` del módulo, `ConsultasAPI.ListarGps`.
- Pruebas: `TestConsultasListarGps` (dos activos y uno inactivo: la fachada y HTTP devuelven `MOVIL ST1001` y `MOVIL ST7916` en orden, sin el inactivo; cursor inválido 400 por ambos caminos). `TestGrants`: `svc_catalogos` lee `catalogos.gps` y no puede insertar ni actualizar.

**Migración:** `0009_gps.sql` y `0010_gps_grants.sql`. Los valores reales de los ~100 dispositivos los carga Operación (DEC-047); no hay semilla.

**Archivos modificados:**
- `go.mod`, `go.sum`
- `migrations/catalogos/0009_gps.sql`, `migrations/catalogos/0010_gps_grants.sql`, `migrations/grants_integration_test.go`
- `internal/gps/gps.go`, `catalogos.go`, `consultas_integration_test.go`
- `CHANGELOG.md`

## 2026:11:04 16:40 — platform-go v0.1.9: un token sin rol ni audiencia se rechaza

**Para quién:** quien llama a `catalogos` con un token. Un token verificado que no trae claim `audiencia` ni `rol` ahora recibe 401 `no_autorizado`; antes se tomaba como audiencia Interno, que no se acota por tenant (DEC-129). Los tokens con `audiencia` explícita, con `rol` `cliente` o con cualquiera de los roles internos se comportan igual que antes.

**Cambios:**
- `go.mod`/`go.sum`: `pf-pkg-platform-go` v0.1.0 → v0.1.9 (PR #41 de platform-go). Sin cambio de código.
- `go mod tidy` subió los indirectos que exige platform-go v0.1.9: `golang.org/x/sync` v0.23.0, `golang.org/x/sys` v0.48.0, `golang.org/x/text` v0.42.0.

**Verificación:** `gofmt` limpio, `go vet ./...`, `go build ./...` (incluye `./cmd/...`), `go test ./...` sin BD y con `CATALOGOS_TEST_DB` (Postgres 16 local), `arch-test` (v0.1.1 del CI y v0.1.9) en verde. Ninguna prueba arma un token sin rol contra el `auth.Verifier` real (las que usan claims sin rol pasan por autenticadores falsos), así que no se tocó ningún fixture.


## 2026:11:02 16:56 — Prueba de la fachada en proceso para tipos de servicio (E9-T4)

**Para quién:** `pf-svc-core`, que cablea `ListarTiposServicio` del bff v0.1.12 en proceso. Para quien mantiene el servicio: deja fijada la superficie de la que core depende.

**Resumen:** no hace falta código nuevo. `ConsultasAPI.ListarValoresCatalogo(ctx, tipo, cursor)` ya existe y es justo lo que llama el handler `GET /api/v1/catalogos-tipo/{tipo}`. core la llama con `catclient.TiposServicio` y `params.Cursor`, igual que el adaptador HTTP del bff fija el tipo. Se agrega una prueba de integración que la ejercita por la fachada.

**Cambios:**
- `consultas_integration_test.go` (nuevo): con un valor de `tipos_servicio` y otro de `lineas_transporte`, `Consultas().ListarValoresCatalogo(ctx, TiposServicio, nil)` devuelve solo `CUSTODIA-ARMADA` sin cursor siguiente; un tipo fuera del enum (`rutas`) da `Validacion`.

**Sin cambio de contrato, de pin ni de HTTP.**

**Archivos modificados:**
- `consultas_integration_test.go`
- `CHANGELOG.md`

## 2026-10-27 (E8-T11 — listado de clientes para el selector de creación de viaje)

**Resumen:** Se implementa `listarClientes` → `GET /api/v1/clientes` (sub-módulo `cliente` en `internal/clientes`, `RepositorioCliente`), hasta ahora en scaffold (`ObtenerCliente` seguía `errNoImplementado`). Es el selector de cliente para crear un viaje por Operación (E8-T11, DEC-026 #3). Solo lectura, paginado por cursor sobre la versión vigente, igual patrón que vehículos/custodios. El contrato (`listarClientes`/`PaginaClientes`/`Cliente`) ya existía desde tracer.8; esta ola le da cuerpo en el servicio. Sin cambio de contrato ni de pin.

**Para quién:** para el `bff`, que proyecta esta operación como su `GET /api/v1/clientes` (E8-T11), y de ahí al panel interno de Operación. `pf-svc-core` cablea el adaptador en proceso `bff→catalogos`.

**Reglas aplicadas (DEC-101, confirmadas con el Lead):**
- **Solo clientes `activo` (DEC-101 #1):** el `WHERE` filtra `estado = 'activo'`; un cliente inactivo no es asignable a un viaje nuevo. El filtro vive en `catalogos` porque es el único punto implementable hoy (el `bff` reenvía la página tal cual, no inspecciona `estado`). Afina el *dónde* de DEC-101 #1 (la decisión lo atribuía al `bff`/`operacion`), sin tocar el alcance.
- **Alcance del `jefe_operativo` NO lo aplica `catalogos` (DEC-101 #2):** `catalogos` es hoja del grafo, sin rol en el token ni vínculo cliente↔usuario; no tiene de dónde derivar el alcance. DEC-101 #2 lo atribuye al `bff`/`operacion`. Es un hueco conocido, no un atajo: la lista que devuelve `catalogos` no está acotada por alcance.
- **`contrato_vigente_id` → `null`:** el schema `Cliente` lo declara (nullable), pero `catalogos.cliente` no tiene esa columna (la relación vive al revés, en `catalogos.contrato.cliente_id`). Para un selector ligero se devuelve `null`, que el contrato permite; resolverlo exigiría un JOIN que nadie pidió.
- **No se proyecta `?ids`:** es la lectura por lote, no un selector (DEC-101 #1). El handler solo lee `?cursor`.

**Cambios:**
- `internal/clientes/cliente.go` (nuevo): `RepositorioCliente.Listar(ctx, cursor)` — SELECT `id, nombre, estado` de `catalogos.cliente` con `vigente_hasta IS NULL AND estado = 'activo'`, keyset por `id`, página 50. `escanearClientes` deja `contrato_vigente_id` en nil.
- `catalogos.go`: campo `clientes` en `Module`, construido en `New`; `ListarClientes` en `ConsultasAPI` + impl; ruta `GET /api/v1/clientes` en `Routes` (solo `?cursor`). Comentarios de `Routes`/`consultas` actualizados (ya no es scaffold el listado).
- `internal/clientes/cliente_integracion_test.go` (nuevo): solo-activos, paginación por cursor (51→50+1 sin repetir ni perder), página vacía. Verde contra Postgres real.

**Verificación:** `go build/vet ./...`, `go test -p 1 ./...` (los de integración en serie, porque comparten el esquema `catalogos`), `arch-test` (hoja, OK) y `go build ./cmd/api` (I5). `GRANT SELECT` sobre `catalogos.cliente` ya existía (0002): la lectura no toca migraciones ni grants.

## 2026:10:15 (E5-T4 — contratos y SLA versionados por vigencia sobre tracer.8)

**Resumen:** Se implementan los sub-módulos `contrato` (en `internal/clientes`) y `sla` (E5-T4 / AI27-76) sobre el contrato `v0.1.0-tracer.8`, que agregó su superficie HTTP. Ambos se versionan por vigencia (no se sobrescriben, P8) y publican `catalogo.actualizado` en la misma transacción (P17), mismo patrón que vehículos (E5-T1) y custodios (E5-T2). Son **INFORMATIVOS en V1** (DEC-022 #4, confirmado por Max en DEC-025): se registran para lectura administrativa y exportación probatoria, pero ningún flujo de E1 los consume para bloquear ni alertar. La lectura `?a_fecha` sostiene la exportación de un viaje cerrado: devuelve la versión que regía en esa fecha, no la actual.

**Desajustes de contrato/BD resueltos (confirmados con PM):**
- **`descripcion`:** los schemas `Contrato` y `Sla` del contrato declaran `descripcion`, pero las tablas de `0001_init.sql` no la tenían. Se agrega como columna opcional (0008).
- **`contrato.estado`:** `0001` creó `estado NOT NULL`, pero el schema `Contrato` no lo expone en V1. Se relaja a NULL (0008) y queda como columna reservada no gobernada por la API; el alta no la escribe.
- **Nota de contrato (no es un error):** el schema de respuesta `Contrato` NO lleva `descripcion` (solo `ContratoEntrada`/`ContratoCambios` la llevan, es de entrada). El schema `Sla` sí la expone en la respuesta pero NO lleva vigencia. La capa de BD persiste todo lo necesario; `escanearContratos`/`escanearSlas` leen las columnas internas (descripcion/vigencia) y solo exponen lo que su schema declara.

**Cambios:**
- `migrations/catalogos/0008_contrato_sla_cols.sql` (nuevo): `ADD COLUMN descripcion` a `contrato` y `sla`; `ALTER COLUMN estado DROP NOT NULL` en `contrato`. Las tablas y sus índices únicos parciales de versión vigente (`un_contrato_vigente_por_cliente`, `un_sla_vigente_por_contrato`) ya existían desde `0001`.
- `internal/clientes/contrato.go` (nuevo): `RepositorioContrato` con `Obtener` (vigente o `?a_fecha`), `Crear` (versión 1 + outbox) y `Actualizar` (cierra vigencia + inserta versión+1 + outbox), con `pgx.BeginFunc` y P17/P8. `escanearContratos` mapea `version` y vigencia; `descripcion` se lee para arrastrarla en el PATCH pero no viaja en la respuesta (el schema no la declara).
- `internal/clientes/doc.go`: contrato pasa de scaffold a implementado.
- `internal/sla/sla.go` (nuevo): `Repositorio` con la misma forma, referenciando `contrato_id`. `escanearSlas` expone `descripcion` (sí está en el schema) y descarta la vigencia (no está en el schema).
- `internal/sla/doc.go`: SLA pasa de scaffold a implementado.
- `catalogos.go`: `ConsultasAPI.ObtenerContrato`/`ObtenerSla` dejan de devolver `errNoImplementado` y delegan en los repos (no encontrado ⇒ 404, I3); `ComandosAPI` gana `CrearContrato`/`ActualizarContrato`/`CrearSla`/`ActualizarSla`; `Routes()` monta `POST /api/v1/contratos`, `GET`/`PATCH /api/v1/contratos/{id}`, `POST /api/v1/sla`, `GET`/`PATCH /api/v1/sla/{id}` (lecturas con `?a_fecha`). Cableado de los repos en `New`/`Module`. Comentarios de `Routes` y `ConsultasAPI` actualizados.
- `internal/clientes/contrato_integracion_test.go` (nuevo): alta que emite evento (P17), actualización que crea versión 2 sin sobrescribir y deja la 1 consultable `?a_fecha` (P8), y no-encontrado.
- `internal/sla/sla_integracion_test.go` (nuevo): el criterio de aceptación central — `?a_fecha` dentro de la vigencia de la v1 devuelve el compromiso v1, no el actual (prueba el valor de `descripcion` entre versiones) — más outbox (P17) y no-encontrado.
- `migrations/grants_integration_test.go`: aserciones de `contrato` y `sla` (INSERT y cerrar vigencia permitidos; el DELETE ya estaba denegado, P8).
- No se agregó migración de grants: `0002` ya otorga `SELECT, INSERT` (de tabla, cubre la columna nueva) y `UPDATE (vigente_hasta)` sobre `contrato` y `sla`.

**Verificado:** `go build ./...` y `go vet ./...` limpios. Suite completa ejecutada **contra Postgres 18 real** (contenedor efímero, `CATALOGOS_TEST_DB` apuntando a él) con `go test ./... -p 1`: en verde, incluyendo `internal/clientes`, `internal/sla` (con `TestSlaVigenteAUnaFecha`) y `TestGrants`.

**Criterios de aceptación (DoD):**
- "Lectura vigente a una fecha": cubierto por `TestSlaVigenteAUnaFecha` y `TestContratoActualizar_CreaNuevaVersionSinSobrescribir`.
- "Cambiar el SLA no afecta el flujo de E1": `catalogos` es HOJA del grafo y NO contiene flujo de viaje; el flujo de E1 vive en `operacion`. La evidencia verificable del lado del código es que `operacion` **no referencia** `sla` ni `contrato` en ninguna parte (verificado por búsqueda: cero coincidencias de `sla`/`contrato` en `pf-svc-operacion/**/*.go`). Una prueba que ejecute el flujo completo "sin SLA vigente" debe vivir en `pf-svc-operacion`, no aquí; se señala como pendiente de ese repo (no es implementable honestamente dentro de `catalogos`).

**Pendiente:** C5 (lectura por lote / expediente de cliente) sigue abierta. La prueba de flujo E1 sin SLA pertenece a `pf-svc-operacion`.

**Archivos modificados:**
- `catalogos.go`
- `internal/clientes/contrato.go`
- `internal/clientes/doc.go`
- `internal/clientes/contrato_integracion_test.go`
- `internal/sla/sla.go`
- `internal/sla/doc.go`
- `internal/sla/sla_integracion_test.go`
- `migrations/catalogos/0008_contrato_sla_cols.sql`
- `migrations/grants_integration_test.go`

## 2026:10:15 (E5-T3 — catálogos de tipo sobre tracer.8)

**Resumen:** Se implementa el sub-módulo `tipos` (E5-T3 / AI27-75) sobre el contrato `v0.1.0-tracer.8`, que cerró la brecha C8 (recurso `/api/v1/catalogos-tipo/{tipo}`). Las cinco listas de valores de V1 (tipos de servicio, líneas de transporte, tipos de unidad —incluye `Patrulla`, ADR 31/DEC-044—, tipos de custodia y zonas de riesgo como lista sin geometría, DEC-017) viven en UNA sola tabla `valor_catalogo` parametrizada por `tipo` (opción A del contrato). Lectura por lote que devuelve `version` (C4/C6) y escritura administrativa `POST`/`PATCH` que versiona por vigencia (no sobrescribe, P8) y emite `catalogo.actualizado` en la misma transacción (P17). Desactivar un valor es un `PATCH` a `estado: inactivo` que crea una nueva versión y no rompe la historia (E5-HU-023).

**Decisiones de la sesión:**
- **A1 — Autorización por rol diferida:** DEC-047 #1 pide que sólo los Coordinadores creen líneas de transporte. No se implementa en E5-T3: `catalogos` no tiene aún mecanismo de autorización por rol de negocio y el contrato no da gancho por tipo. La escritura no distingue rol; queda anotado en `internal/tipos/doc.go` y en el README.
- **B2 — Subtipo en el evento:** `catalogo.actualizado` usa `entidad = "valor_catalogo"` para las cinco listas (comparten tabla) y lleva en el payload mínimo un `tipo` con la lista concreta (p. ej. `lineas_transporte`), para que el consumidor invalide caché por lista sin releer. Sigue siendo metadato (tipo + identidad), nunca el contenido; el `AgregadoID` (clave de orden) sigue siendo la identidad del valor.

**Cambios:**
- `migrations/catalogos/0006_valor_catalogo.sql` (nuevo): tabla `valor_catalogo` versionada por vigencia (PK `(id, version)`), con índice único parcial de versión vigente, índice de lectura por lote `(tipo)` e índice único `(tipo, codigo)` entre vigentes. El `tipo` se valida en el caso de uso, no con un CHECK (agregar una lista futura no debe exigir migración de constraint). Sin geometría para `zonas_riesgo` (DEC-017).
- `migrations/catalogos/0007_valor_catalogo_grants.sql` (nuevo): privilegio mínimo — SELECT/INSERT y UPDATE solo de `vigente_hasta`, sin DELETE (P8).
- `internal/outbox.go`: `EntidadActualizada` gana el campo opcional `SubTipo`; cuando viene, se agrega como `tipo` al payload (B2). Las entidades de una sola tabla (cliente/contrato/sla/custodio/vehiculo) no lo llevan.
- `internal/tipos/tipos.go` (nuevo): repositorio con `Listar` (cursor, por `tipo`), `Crear` y `Actualizar` (C7) con `pgx.BeginFunc` + outbox en la misma tx (P17). `ValidarTipo` rechaza un `tipo` fuera del enum (el handler lo traduce a 400). `escanearValores` mapea `version` pero no las vigencias (el schema `ValorCatalogo` no las expone).
- `internal/tipos/doc.go`: reescrito — C8 implementada; nota del pendiente de autorización por rol (A1).
- `catalogos.go`: `ConsultasAPI` gana `ListarValoresCatalogo`; `ComandosAPI` gana `CrearValorCatalogo` y `ActualizarValorCatalogo`; `Routes()` monta `GET`/`POST /api/v1/catalogos-tipo/{tipo}` y `PATCH /api/v1/catalogos-tipo/{tipo}/{id}`. Cableado de `*tipos.Repositorio` en `New`/`Module`. Tipo inválido ⇒ validación (400); valor no encontrado ⇒ 404 (I3).
- `internal/tipos/tipos_test.go` (nuevo): unitarias de `ValidarTipo` (acepta los cinco, rechaza desconocidos).
- `internal/outbox_test.go`: dos unitarias nuevas para B2 (subtipo presente en `valor_catalogo`; ausente en entidades de una sola tabla).
- `internal/tipos/tipos_integracion_test.go` (nuevo): integración contra Postgres — alta que emite evento con subtipo (P17/B2), desactivación que no rompe la historia (E5-HU-023/P8), lectura por lote acotada al tipo (C4/C6), y rechazo de tipo inválido. Se saltan sin `CATALOGOS_TEST_DB`.
- `migrations/grants_integration_test.go`: aserciones de `valor_catalogo` (INSERT y cerrar vigencia permitidos; DELETE y UPDATE de otra columna denegados, P8).
- `README.md`: `tipos` pasa a implementado; C8 cerrada en la tabla de brechas; sección de catálogos de tipo con el pendiente A1; corrección del diferido a V2 (geometría de zonas, no la lista; kit de seguridad retirado).

**Verificado:** `go build ./...` y `go vet ./...` limpios; `gofmt` aplicado a los archivos nuevos/tocados. Pruebas unitarias en verde (`internal`, `internal/tipos`). Las pruebas de integración (`tipos`, `custodios`, `vehiculos`, `TestGrants`) requieren Postgres y `CATALOGOS_TEST_DB`; no se ejecutaron en este entorno (sin base), igual que compilan y siguen el patrón ya probado de E5-T1/T2.

**Pendiente:** C5 y C10 siguen abiertas (otras historias). Autorización por rol de líneas (A1) anotada, sin implementar. `cmd/api` aún no aplica migraciones al arrancar (TODO).

**Archivos modificados:**
- `catalogos.go`
- `internal/outbox.go`
- `internal/outbox_test.go`
- `internal/tipos/tipos.go`
- `internal/tipos/tipos_test.go`
- `internal/tipos/tipos_integracion_test.go`
- `internal/tipos/doc.go`
- `migrations/catalogos/0006_valor_catalogo.sql`
- `migrations/catalogos/0007_valor_catalogo_grants.sql`
- `migrations/grants_integration_test.go`
- `README.md`

## 2026:10:15 (E5-T2 — superficie de custodios sobre tracer.8)

**Resumen:** Se implementa la superficie completa del sub-módulo `custodios` (E5-T2 / AI27-74) sobre el contrato `v0.1.0-tracer.8`, espejando la vertical de vehículos de E5-T1. Lectura paginada y por lote, lectura vigente o a una fecha con `version`, aptitud informativa, y escritura administrativa `POST`/`PATCH` que versiona por vigencia (no sobrescribe, P8) y emite `catalogo.actualizado` en la misma transacción (P17). El custodio referencia al usuario de `identidad` por identificador (`usuario_id`), nunca por FK entre schemas (P1).

**Cambios:**
- `go.mod`: pin de `api-client-go` subido de `v0.1.0-tracer.6` a `v0.1.0-tracer.8`. El cliente publicado de tracer.6 no traía la superficie de escritura de custodios (sin `CustodioEntrada`/`CustodioCambios` ni `version`/`usuario_id`/vigencias en `Custodio`); tracer.8 la publica. Sin `replace` local.
- `migrations/catalogos/0005_custodio_cols.sql` (nuevo): `ALTER TABLE catalogos.custodio ADD COLUMN telefono TEXT`. La tabla `custodio` ya existía desde `0001` (versionada por vigencia) y sus grants desde `0002`; esta migración solo agrega el atributo de contacto que el contrato expone. No requiere fase de grants nueva: `0002` otorga SELECT/INSERT (nivel tabla) y UPDATE solo de `vigente_hasta` sobre `custodio`.
- `internal/custodios/custodios.go` (nuevo): repositorio con `Listar` (cursor), `ListarPorLote` (C4), `Obtener` (vigente o a una fecha, C9), `Aptitud` (informativa por `estado`, DEC-055), `Crear` y `Actualizar` (C7) con `pgx.BeginFunc` + outbox en la misma tx (P17, `Entidad: "custodio"`). `escanearCustodios` mapea `version` y vigencia (C6); helper `textoUUID` para el `usuario_id` TEXT↔UUID. A diferencia de vehículo: sin `cliente_id`, enums `activo`/`inactivo`, y la aptitud no evalúa documentos (no existe tabla).
- `catalogos.go`: `ConsultasAPI` ampliada (`ListarCustodios`, `ListarCustodiosPorLote`, `ObtenerCustodio`); `ComandosAPI` ampliada (`CrearCustodio`, `ActualizarCustodio`); `AptitudCustodio` deja de ser stub. `Routes()` monta `GET /custodios` (con `?ids` para lote, excluyente con `cursor`), `POST /custodios`, `GET /custodios/{id}` (con `?a_fecha`), `PATCH /custodios/{id}` y la aptitud. Reutiliza los helpers de vehículos.
- `internal/custodios/custodios_test.go` (nuevo): 3 pruebas unitarias de aptitud (fake de `pgx.Row`; la aptitud del custodio hace un solo `QueryRow`).
- `internal/custodios/custodios_integracion_test.go` (nuevo): integración contra Postgres — `TestCrear_EmiteEventoEnLaMismaTx` (P17), `TestActualizar_CreaNuevaVersionSinSobrescribir` (P8/C9), `TestActualizar_ConUsuarioId` (round-trip de `usuario_id`, P1), `TestListarPorLote` (C4). Se saltan sin `CATALOGOS_TEST_DB`.
- `migrations/grants_integration_test.go`: se agrega la aserción de que `svc_catalogos` puede cerrar la vigencia de un custodio (UPDATE `vigente_hasta`) y NO puede reescribir una versión (UPDATE `nombre` denegado, P8).
- `README.md`: pin a `tracer.8`; `custodios` pasa de scaffolding a implementado; tabla de brechas y pendientes de modelado de E5-T2.

**Decisiones de modelado (reportadas, pendientes de Operación/Lead):**
- `GET /custodios/{id}/aptitud` recibe `cliente_id` obligatorio por contrato (simetría con vehículo), pero el custodio no pertenece a un cliente: el parámetro se acepta y **no acota** la evaluación. La aptitud es por `estado` (DEC-055, informativa).
- El contrato expone `telefono`; se agregó la columna. Documentos de aptitud del custodio quedan "Por confirmar" (E5-HU-022): no se crea tabla sin consumidor.

**Verificado:** `go build ./...`, `go vet ./...` limpios; `arch-test@v0.1.1` OK (catalogos sigue hoja). Pruebas de integración ejecutadas contra Postgres 18 real (Docker): `custodios`, `vehiculos` y `TestGrants` en verde. `go build ./cmd/api` OK (I5 standalone).

**Pendiente:** C5, C8 y C10 siguen abiertas (otras historias). `cmd/api` aún no aplica migraciones al arrancar (TODO).

**Archivos modificados:**
- `go.mod`, `go.sum`
- `catalogos.go`
- `internal/custodios/custodios.go`
- `internal/custodios/custodios_test.go`
- `internal/custodios/custodios_integracion_test.go`
- `migrations/catalogos/0005_custodio_cols.sql`
- `migrations/grants_integration_test.go`
- `README.md`

## 2026:10:13 (E5-T1 — superficie de vehículos sobre tracer.6)

**Resumen:** Se implementa la superficie completa del sub-módulo `vehiculos` (E5-T1 / AI27-73) sobre el contrato `v0.1.0-tracer.6`, que cerró las brechas C3/C4/C6/C7/C9 de catálogos. Lectura paginada y por lote, lectura vigente o a una fecha con `version`, aptitud informativa, y escritura administrativa `POST`/`PATCH` que versiona por vigencia (no sobrescribe, P8) y emite `catalogo.actualizado` en la misma transacción (P17).

**Cambios:**
- `go.mod`: pin de `api-client-go` subido a `v0.1.0-tracer.6` (sin `replace` local).
- `migrations/catalogos/0003_vehiculo.sql` y `0004_vehiculo_grants.sql`: tablas `vehiculo` y `vehiculo_documento` versionadas por vigencia (PK `(id, version)`, índice único parcial por vigencia, índice `(cliente_id, estado)` y por vigencia de documento), con grants de privilegio mínimo (SELECT/INSERT, UPDATE solo de `vigente_hasta`, sin DELETE).
- `internal/vehiculos/vehiculos.go`: repositorio con `Listar` (cursor), `ListarPorLote` (C4), `Obtener` (vigente o a una fecha, C9), `Aptitud` (informativa, DEC-055), `Crear` y `Actualizar` (C7) con `pgx.BeginFunc` + outbox en la misma tx (P17). `escanearVehiculos` mapea `version` y vigencia (C6). Las columnas de BD son `vigente_desde`/`vigente_hasta`; el contrato las expone como `vigencia_*`.
- `catalogos.go`: `ConsultasAPI` ampliada (`ListarVehiculosPorLote`, `ObtenerVehiculo`); nueva `ComandosAPI` (`CrearVehiculo`, `ActualizarVehiculo`) expuesta por `Comandos()`; `Routes()` monta `GET /vehiculos` (con `?ids` para lote, excluyente con `cursor`), `POST /vehiculos`, `GET /vehiculos/{id}` (con `?a_fecha`), `PATCH /vehiculos/{id}` y la aptitud; helpers `parsearIDs` y `parsearAFecha`. Traducción de `ErrNoEncontrado` a 404 (I3).
- `internal/vehiculos/vehiculos_test.go`: 4 pruebas unitarias de aptitud (fake de `pgx.Row`).
- `internal/vehiculos/vehiculos_integracion_test.go` (nuevo): integración contra Postgres — `TestCrear_EmiteEventoEnLaMismaTx` (P17), `TestActualizar_CreaNuevaVersionSinSobrescribir` (P8/C9), `TestListarPorLote` (C4). Se saltan sin `CATALOGOS_TEST_DB`.
- `migrations/grants_integration_test.go`: aserciones de la tabla `vehiculo`.
- `README.md`, `internal/vehiculos/doc.go`, `migrations/catalogos/0003_vehiculo.sql`: documentación actualizada a `tracer.6` (brechas C3/C4/C6/C7/C9 cerradas e implementadas).

**Verificado:** `go build ./...`, `go vet ./...`, `gofmt` limpio en archivos nuevos, `arch-test@v0.1.1` OK (catalogos sigue hoja). Pruebas de integración ejecutadas contra Postgres 16 real (Docker): 7/7 de `vehiculos` + `TestGrants` en verde. Un bug de nombre de columna (`vigencia_desde` vs `vigente_desde`) se detectó y corrigió gracias a esas pruebas.

**Pendiente:** C5, C8 y C10 siguen abiertas (otras historias). `cmd/api` aún no aplica migraciones al arrancar (TODO).

**Archivos modificados:**
- `go.mod`, `go.sum`
- `catalogos.go`
- `internal/vehiculos/doc.go`
- `internal/vehiculos/vehiculos.go`
- `internal/vehiculos/vehiculos_test.go`
- `internal/vehiculos/vehiculos_integracion_test.go`
- `migrations/catalogos/0003_vehiculo.sql`
- `migrations/catalogos/0004_vehiculo_grants.sql`
- `migrations/grants_integration_test.go`
- `README.md`

## 2026:10:07 16:25

**Resumen:** Se exporta `PresupuestoRevocacion` para la arista restringida a `identidad` (RevocacionPort), por la obligación I3. Brecha detectada al cablear el prompt 09: el adaptador EN PROCESO de `pf-svc-core` para la revocación no tenía de dónde leer el presupuesto, porque el consumidor no lo exportaba.

**Cambios:**
- `catalogos.go`: se agrega `PresupuestoRevocacion` (`2 * time.Second`) exportado, junto al puerto `RevocacionPort`. `core` lo lee de aquí para el adaptador en proceso, en vez de duplicar el número (I3, ADR 17). El comentario distingue este presupuesto (una llamada puntual) del umbral de frescura del canal (15 s / 30 s, ADR 26). Se agrega el import de `time`.

**Verificado:** gofmt limpio, `go vet ./...`, `go build ./...`, `go test ./...`, build `-mod=readonly`, arch-test@v0.1.1 OK.

**Archivos modificados:**
- `catalogos.go`

## 2026:10:06 12:55

**Resumen:** Se reemplazó la plantilla de Pull Request (venía copiada del frontend) por una adaptada al stack Go de AI27.

**Cambios:**
- Se reescribió `.github/pull_request_template.md`: la anterior era la del portal-cliente (comandos pnpm, invariantes de UI, librerías prohibidas de frontend), que no aplica a un repo Go. La nueva cubre invariantes de arquitectura (I1-I5, contrato primero), base de datos, eventos/bus, verificación (go build/vet/test, arch-test, gofmt), CHANGELOG y convenciones.

**Archivos modificados:**
- `.github/pull_request_template.md`

## 2026:10:06 11:45

**Resumen:** Se corrigió el workflow de CI para autenticar siempre contra los repos privados de la organización.

**Cambios:**
- El paso que configuraba las credenciales de git tenía la guarda `if: ${{ env.GH_PAT != '' }}`, pero `GH_PAT` solo estaba definido en el `env` de ese mismo paso; el `if` se evalúa antes de aplicar ese `env`, así que la condición era siempre falsa y el paso se saltaba, dejando a `go mod download` sin credenciales (error 403 / "could not read Username").
- Se promovió `GH_PAT` al `env` del job (visible para los pasos) y se configuró el acceso sin guarda, con un paso previo que falla con un mensaje claro si el secreto no está.
- El secreto `GH_PAT` es a nivel de repo (requerido en el plan Free: los secretos de organización no llegan a repos privados).

**Archivos modificados:**
- `.github/workflows/ci.yml`

## 2026:10:06 10:13

**Resumen:** Esqueleto inicial del módulo `catalogos` (prompt 02, ADR 31, DEC-050). Hoja del grafo; sin lógica de negocio real todavía. Contrato fijado en `pf-pkg-contracts` v0.1.0-tracer.3.

**Cambios:**
- `go.mod`: requiere solo `pf-pkg-contracts/api-client-go` v0.1.0-tracer.3 y `pf-pkg-platform-go` v0.1.0; sin otro `pf-svc-*`, sin `replace` ni `go.work`.
- `catalogos.go`: superficie pública `New(Pools, Deps)`, `Routes`, `Workers` y `Consultas()`, tipada con tipos del contrato, exponiendo solo los `operationId` presentes en tracer.3 (lectura de cliente/contrato/SLA y aptitud informativa de custodio/"unidad").
- `ports.go`: declara la ausencia de aristas de dominio (hoja); solo la arista restringida a `identidad` para revocación (DEC-051/058).
- `migrations/catalogos/0001_init.sql`: esquema `catalogos`, rol `svc_catalogos` y su único GRANT, `outbox`, `inbox_evento`, y las tablas desbloqueadas (cliente, contrato, sla, custodio) versionadas por vigencia. Sin tabla `unidad`, disponibilidad ni reserva (ADR 31). Campos reales como TODO, no inventados.
- `internal/outbox.go`: escribe `catalogo.actualizado` (tipo + identidad + versión, nunca payload) en la misma transacción que la mutación, con prueba.
- Sub-módulos `clientes`, `sla`, `vehiculos`, `custodios`, `tipos` (doc + alcance); `rutas` y `parametros` solo declaran su diferimiento a V2.
- `cmd/api`: arranque standalone (I5) con `/health` y `/ready` y pool de `svc_catalogos`.
- CI y `tools.go` (fija las dependencias del `arch-test` que corre por `go run`).
- Brechas de contrato reportadas (ola 1 / tracer.4): C3 (átomo vehículo aún modelado como `unidades` de ADR 24), C4/C5 (lecturas por lote), C6 (versión en lecturas), C7 (admin POST/PATCH), C8 (catálogos de tipo), C9 (lectura a una fecha de átomos), C10 (versión en `catalogo.actualizado`).

**Archivos modificados:**
- `go.mod`
- `go.sum`
- `.gitignore`
- `README.md`
- `catalogos.go`
- `ports.go`
- `tools.go`
- `cmd/api/main.go`
- `internal/clientes/doc.go`
- `internal/sla/doc.go`
- `internal/vehiculos/doc.go`
- `internal/custodios/doc.go`
- `internal/tipos/doc.go`
- `internal/rutas/doc.go`
- `internal/parametros/doc.go`
- `internal/outbox.go`
- `internal/outbox_test.go`
- `migrations/catalogos/0001_init.sql`
- `migrations/migrations.go`
- `.github/workflows/ci.yml`
