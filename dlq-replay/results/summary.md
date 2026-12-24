| Scenario | `mark-first` | `new-key` | `stable-key` | `status-check` | `lookup` | `lookup-sweep` |
|---|---:|---:|---:|---:|---:|---:|
| no fault | 0 | 0 | 0 | 0 | 0 | 0 |
| reply lost once | 55–60 paid, not recorded | 55–60 paid twice | 0 | 0 | 0 | 0 |
| worker killed | 21–24 never paid, paid, not recorded | 21–24 paid twice | 0 | 0 | 0 | 0 |
| outage, DLQ replayed | 55–60 never paid | 0 | 0 | 0 | 0 | 0 |
| error saved under the key, DLQ replayed | 55–60 never paid | 0 | 55–60 never paid | 55–60 never paid | 0 | 0 |
| replies lost, DLQ replayed after keys expire | 55–60 paid, not recorded | 55–60 paid twice | 55–60 paid twice | 55–60 paid twice | 0 | 0 |
| outage, cancelled before replay | 0 | 55–60 paid after cancel | 55–60 paid after cancel | 0 | 0 | 0 |
| outage, DLQ expired before replay | 55–60 never paid | 55–60 never paid | 55–60 never paid | 55–60 never paid | 55–60 never paid | 0 |
