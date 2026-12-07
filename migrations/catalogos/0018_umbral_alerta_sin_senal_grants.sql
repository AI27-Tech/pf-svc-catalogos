-- 0018_umbral_alerta_sin_senal_grants.sql — privilegio mínimo de la tabla de 0017.
-- Igual que 0014: SELECT, INSERT (upsert defensivo) y UPDATE; sin DELETE. Ningún
-- GRANT fuera de svc_catalogos (I1). Idempotente.
GRANT SELECT, INSERT, UPDATE ON catalogos.umbral_alerta_sin_senal TO svc_catalogos;
