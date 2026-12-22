-- 0002_task_states: rename task states to the public API names and keep a failure reason per task

ALTER TABLE tasks RENAME COLUMN error TO failure_reason;

UPDATE tasks SET failure_reason = (
  SELECT CASE
    WHEN instr(e.message, '->Failed: ') > 0 THEN substr(e.message, instr(e.message, '->Failed: ') + length('->Failed: '))
    WHEN instr(e.message, '->Cancelled: ') > 0 THEN substr(e.message, instr(e.message, '->Cancelled: ') + length('->Cancelled: '))
  END
  FROM task_events e
  WHERE e.task_id = tasks.id AND e.type = 'state'
  ORDER BY e.id DESC
  LIMIT 1
)
WHERE state IN ('Failed', 'Cancelled');

UPDATE tasks SET state = 'timed_out', failure_reason = 'timeout'
WHERE state = 'Failed'
  AND EXISTS (
    SELECT 1 FROM task_events e
    WHERE e.task_id = tasks.id AND e.type = 'state' AND e.message = '->Failed: timeout'
  );

UPDATE tasks SET state = 'queued'    WHERE state = 'Created';
UPDATE tasks SET state = 'running'   WHERE state = 'Running';
UPDATE tasks SET state = 'succeeded' WHERE state = 'Completed';
UPDATE tasks SET state = 'failed'    WHERE state = 'Failed';
UPDATE tasks SET state = 'cancelled' WHERE state = 'Cancelled';
