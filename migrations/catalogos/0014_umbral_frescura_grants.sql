-- 0014_umbral_frescura_grants.sql — privilegio mínimo de la tabla de 0013.
-- El servicio lee el umbral y lo reemplaza en sitio (fila única, sin
-- versionado, ver 0013): SELECT, INSERT (upsert defensivo si faltara la fila)
-- y UPDATE. Sin DELETE. Ningún GRANT fuera de svc_catalogos (I1). Idempotente.
GRANT SELECT, INSERT, UPDATE ON catalogos.umbral_frescura TO svc_catalogos;
