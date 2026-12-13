# web-db

A web service built from a repository, a Postgres database and two volumes (uploads for the app, data for Postgres).

- `DATABASE_URL: ${{ db.DATABASE_URL }}` references the database by its key (`db`, its hostname); Postgres exports `DATABASE_URL` from its `POSTGRES_*` variables.
- `POSTGRES_PASSWORD` and `SESSION_SECRET` are secrets generated on the first apply (`value: "${{ secret(32) }}"`), then kept. They never appear in the file: `kild pull` writes `{ secret: true }`.

```sh
kild apply --create-project --create-environments   # creates project web-db with production
kild pull                                           # canonical form; secrets as placeholders
kild plan                                           # no changes (exit code 0)
```
