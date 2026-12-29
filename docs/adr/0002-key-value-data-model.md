# 2. A key-value data model, not rows or columns

Status: accepted, recorded 2026-12-28.

## Context

The project exists to show how a database stores data safely: log, versions, recovery and
replication. The data model decides how much work goes into other things.

## Decision

Klebase stores ordered pairs of bytes: a key and an opaque value, grouped into stores.
There are no columns, types or schema.

## Consequences

- Good: the work goes into storage, not into schemas, types, NULLs and a query language.
- Good: rows can be built on top, with the primary key as the key and the encoded columns
  as the value. CockroachDB and TiDB store SQL rows as key-value pairs.
- Bad: the server cannot read or change one column; changing one field rewrites the value.
- Bad: the application owns the encoding and its changes over time.

## Alternatives

- Row layout: useful when the server must understand columns, as for SQL. It needs a
  schema first.
- Column layout: best for reading few columns of many rows (analytics). It makes single-row
  reads and writes, the main use here, more expensive.

See: Q&A 62 and 86.
