### Fixed

- A duplicate active task's pane is no longer recorded as reaped while
  it may still be running (LOOM-326). The duplicate-task heal failed the
  extra task but stamped `reaped_at` whatever happened next: an executor
  lookup error, a failed session check and a failed kill were all
  dropped, so an agent could keep running untracked while every cleanup
  path treated the task as settled. The stamp is now set only once the
  pane is confirmed gone or the kill succeeded; anything else is logged
  (`task_id`, session, error) and the task is left failed but unreaped,
  for the next fresh launch in its workspace or the workspace's deletion
  to retire. A kill that keeps failing now fails those launches loudly.
