# Restore

    docker cp t10sub2-YYYYmmdd-HHMMSS.dump t10sub2-postgres-dev:/tmp/r.dump
    docker exec t10sub2-postgres-dev pg_restore -U t10sub2 -d t10sub2 --clean --if-exists /tmp/r.dump

Stop the t10sub2 app container first. To rehearse, restore into a scratch
database (`createdb -U t10sub2 scratch`, then `-d scratch`) instead.
