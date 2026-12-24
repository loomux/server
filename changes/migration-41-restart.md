### Fixed

- A server stopped at the wrong moment of its first start on 0.5 starts again. The upgrade's migration 41 was applied but not yet recorded, and every later start failed with "duplicate column name: one_shot".
