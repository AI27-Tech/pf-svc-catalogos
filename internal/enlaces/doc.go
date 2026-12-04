// Package enlaces guarda el enlace de un vehículo de Motive con un vehículo del
// catálogo (E2-T12, DEC-163, contrato tracer.53). El enlace se versiona por
// VIGENCIA (P8): cambiar o quitar cierra la fila vigente y, si procede, abre
// otra; nunca se reescribe ni se borra. Cada fila que se abre o se cierra
// publica `enlace_motive.cambiado` en la outbox, en la MISMA transacción (P17).
//
// No guarda la unidad (sale del roster, DEC-163 #2). La guarda de rol la aplica
// el bff, no este paquete.
package enlaces
