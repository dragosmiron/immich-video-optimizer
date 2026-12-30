---
status: accepted
---

# Support Immich v4+ only

Immich v4 removed `PUT /api/assets/{id}` and `PUT /api/stacks/{id}` (replaced by `PATCH`), deprecated the flat query fields on `POST /api/search/metadata` in favor of `filter` + `cursor`/`orderBy`, and no longer uses legacy `deviceAssetId`/`deviceId` upload/response fields. Rather than maintaining version-branched request paths and dual-version fallbacks for v3 and v4, we target Immich v4+ exclusively and fail fast when `/api/server/version` reports major version < 4.

## Considered Options

- **v4-only with version preflight check (chosen):** Simpler client code, single request shape for asset/stack updates and search, clear error message on older servers.
- **`PATCH` with `PUT` fallback on 404/405:** Keeps v3 working, but doubles test coverage and hides API drift behind fallback logic.

## Consequences

- Immich v3 servers are unsupported and fail fast at startup/connect or before scan/optimize with an "Immich v4+ required" error.
- Search uses v4 `SearchFilter` + `cursor`/`orderBy`, `ExifInfo.Description` is the sole description source, and `deviceAssetId`/`deviceId` are removed from uploads, models, and session state.
