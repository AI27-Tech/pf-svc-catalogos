-- 0015_enlace_motive.sql — enlace de un vehículo de Motive con un vehículo del
-- catálogo (E2-T12, DEC-163). Contrato tracer.53: obtenerEnlaceMotiveVehiculo,
-- crearEnlaceMotive, cambiarEnlaceMotive, quitarEnlaceMotive y
-- listarEnlacesMotive; evento `enlace_motive.cambiado`.
--
-- Versionado por VIGENCIA (DEC-163 #14, P8): una fila por vigencia, con id
-- propio (`enlace_id`, el agregado del evento). Cambiar o quitar el enlace
-- CIERRA la fila (vigente_hasta + causa_cierre) y, si procede, abre otra; nunca
-- se reescribe ni se borra. La vigencia es el intervalo semiabierto
-- [vigente_desde, vigente_hasta): `vigente_hasta` > `vigente_desde`, y en un PUT
-- el `vigente_hasta` de la fila cerrada es IGUAL al `vigente_desde` de la nueva.
--
-- No guarda la unidad (sale del roster, DEC-163 #2) ni referencia a
-- `catalogos.gps` (#1). `vehiculo_id` va sin FK: `catalogos.vehiculo` es
-- versionado y su PK es (id, version), igual que vehiculo_documento en 0003.
--
-- Las dos restricciones de unicidad son índices parciales sobre la fila vigente:
-- a lo más un enlace vigente por vehículo y a lo más uno por (fuente,
-- vehicle_id). Son la red final contra dos altas concurrentes; el caso de uso
-- además bloquea la fila del vehículo y responde 409 con mensaje propio.
--
-- Va DESPUÉS de 0002 (que retiró los privilegios por defecto): los GRANT van en
-- 0016, en su propio archivo y acotados a esta tabla. Idempotente.
CREATE TABLE IF NOT EXISTS catalogos.enlace_motive (
  enlace_id      UUID        PRIMARY KEY,
  -- Procedencia del vehículo externo; hoy siempre 'motive'.
  fuente         TEXT        NOT NULL DEFAULT 'motive' CHECK (fuente <> ''),
  -- Identificador del vehículo en Motive (cadena opaca, sin espacios; lo valida
  -- el caso de uso porque \s de Postgres no cubre los espacios Unicode).
  vehicle_id     TEXT        NOT NULL CHECK (vehicle_id <> ''),
  vehiculo_id    UUID        NOT NULL,
  vigente_desde  TIMESTAMPTZ NOT NULL DEFAULT now(),
  vigente_hasta  TIMESTAMPTZ,
  -- Por qué se ABRIÓ la fila: 'alta' (primer enlace del vehículo) o 'cambio'
  -- (el PUT). Es la `causa` del evento de apertura.
  causa          TEXT        NOT NULL CHECK (causa IN ('alta', 'cambio')),
  -- Por qué se CERRÓ: nulo mientras está abierta. Es la `causa` del evento de cierre.
  causa_cierre   TEXT        CHECK (causa_cierre IN ('cambio', 'quitado', 'baja_vehiculo')),
  CHECK (vigente_hasta IS NULL OR vigente_hasta > vigente_desde),
  CHECK ((vigente_hasta IS NULL) = (causa_cierre IS NULL))
);

-- A lo más un enlace vigente por vehículo del catálogo.
CREATE UNIQUE INDEX IF NOT EXISTS un_enlace_motive_vigente_por_vehiculo
  ON catalogos.enlace_motive (vehiculo_id) WHERE vigente_hasta IS NULL;

-- A lo más un enlace vigente por vehículo de Motive.
CREATE UNIQUE INDEX IF NOT EXISTS un_enlace_motive_vigente_por_vehicle_id
  ON catalogos.enlace_motive (fuente, vehicle_id) WHERE vigente_hasta IS NULL;

-- Historia de un vehículo, de la vigencia más reciente a la más antigua.
CREATE INDEX IF NOT EXISTS enlace_motive_por_vehiculo_idx
  ON catalogos.enlace_motive (vehiculo_id, vigente_desde DESC);
