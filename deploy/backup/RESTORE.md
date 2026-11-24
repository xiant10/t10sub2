# Restore

    docker cp sub2api-YYYYmmdd-HHMMSS.dump sub2api-postgres-dev:/tmp/r.dump
    docker exec sub2api-postgres-dev pg_restore -U sub2api -d sub2api --clean --if-exists /tmp/r.dump

Stop the sub2api app container first. To rehearse, restore into a scratch
database (`createdb -U sub2api scratch`, then `-d scratch`) instead.
