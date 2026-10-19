# OFFSOURCE startup integration: отдельный PROD logcfg writer

Кандидат не применён. Владение: только entrypoint-mcp.sh, optional compose example и этот operator contract. Go handlers/mapping/tools.json принадлежат другому автору и не менялись. Baseline HEAD52166fe/entrypoint2fd6e960; реальные projectdocker/base+overlays/image backups из actual-deployment-preflight сохранены. Никакого CAS/build/deploy/commit/native ops.

## Env и capability

PROD disabled, если все ONEC_PROD_LOGCFG_* отсутствуют: DEV branch выполняет прежние команды/аргументы. Настроен хотя бы один PROD env → обязательны HOST, KEY_FILE, KNOWN_HOSTS_FILE; PORT optional22. Нет host/user из MCP tool arguments, фиксированная identity `onec-logcfg-writer`, remote `/config`, local `/app/prod-techlog-config`. host/port/absolute files проверяются, key regular non-symlink mode400/600, pin nonempty. Missing/invalid secrets/host/occupied target → clear fail, no DEV fallback/no MCPexec. Не снимать reader -R: прежний reader неизменен.

Dedicated external volume `onec-logcfg-writer-secrets` уже подготовлен infra по последнему handoff, НЕcompose/agent. ТолькоMCP readonlymount `/run/mcp-prod-logcfg-writer`; толькоrole key+проверенный known_hosts; parser/repo/registry/argv keybytes не получают. Host fingerprint взять у infra по независимой проверке, не TOFU/ssh-keyscan-trust. Новый ключ/роль планирует и выдаёт infra по user-authorized scheme, кандидат их не создаёт. 0600 runtimecopy в own0700/tmp нужен для SSHFS reconnect; копия сохраняется после exec пока работаетmount, не stdout/env; при failed startup удаляется. External secretvolume не изменяется.

SSHFS-only readiness: StrictHostKeyChecking=yes, exactpinfile, BatchMode=yes, IdentitiesOnly=yes, ConnectTimeout5/ConnectionAttempts1; никаких PROD ssh echo/shell commands. Mountпроверяется mountpoint. uid100/gid101/allow_other/umask0022 соответствуют существующему appuser. Используется установленный SSHFS capability текущегоMCP; новыйtool/backend не нужен. Bothbranches заканчиваются ровноОДНИМ exec su-exec appuser:appgroup /app/mcp. Если PROD mount failed после успешного ownDEVmount, startupcleanups снимают только собственные mount/keys; foreignpreexistingPRODmount не снимается (failbeforeattempt).

## Infra handshake до optional overlay

1. Separate роль `onec-logcfg-writer`, fixed forced internal-sftp/chroot только `/config`, HOST source `/opt/gbig-onec/logcfg` RWdirectory. No shell/password/TTY/forwarding. Старый `onec-log-reader` остаётся forced-R. Existing pinned endpoint; не публиковать credentials.
2. Native тот жеHOSTsource mountedRO в `/root/.1cv8/1C/1cv8/conf`, outputpersistentROexport отдельно. Current containerMemory=MemorySwap10GiB сохраняетсяinfra декларацией; этоткандидат1Cне пересоздаёт.
3. Default logcfg cycle использует `logcfg.xml`, `logcfg.xml.OLD`, `logcfg.xml.OLD.absent`; это имена default cycle, НЕ security filename allowlist. Legacy API `config_path` допускает другой basename ВНУТРИ resolved config_dir с соответствующими sidecars и own temporary files. Security boundary — DIRECTORY: source/path resolution и SFTP chroot/configRW, не per-filename enforcement. Маркер отсутствия/backup относятся к конкретному выбранному config path; default-cycle checks не доказывают запрет других basename. No foreignbackup overwrite.
4. Infra даёт только наличиеrole/key/pin, actual directory binding/owner/access и отсутствие других chrootdata, без секретов. После deployment startup actualready → separate source config_dir=/app/prod-techlog-config; config_writable всё ещёFALSE до meaningfulfileAPI/restoreproof. Нет автоматическогоflagtrue из env.

## Проверка и пределы

sh -n PASS. Однократный offline manualfunctional в tempdirs подменил ssh/sshfs/mountpoint/umount/su-exec/sleep и пути ТОЛЬКО в temporary copy: legacy-no-mount, DEVonly, PRODonly, both, missingkey, missingpin, SFTPfailure. Success exec ровно1, failure0; configuredmissing failsbeforeDEV; failure cleans ownruntimekey/mount; PROD ssh remote commands0. Это не новая test suite/TDD, не настоящий SSH/native proof. Tempdirs удалены; manual artifactmanual-functional.safe.json. Реальный role endpoint на момент stub-проверки не был предоставлен; теперь infra readiness подтверждена нижним actual handoff, runtime startup proof ещё pending.

Будущий runtime этап только localMCP canonicalimage/recreate поROOTGO с currentoverlays/rollback, изолированныйDEVfileAPIfunctional. Parser остаётсяSTOPPED и offsets неизменны. Native profile application, ROoutputmount, TJ ingestion и семантикаIB требуют отдельных actualproof; XML/fileAPI не доказывают MCPget_techlog/nativecapture. Никаких nativejobs/financialcalls/restarts1C здесь.

## Один owner первого native capture, не две конкурирующие цепочки

Первый PROD native capture: один infra HOST capture.py владеет originalABSENT/backup/apply/expectedSHA/watchdog/restore; MCP только get наблюдает активность/последующее absence. НЕ запускать capture.py поверх уже MCPconfigure profile: иначе он сохранит активный профиль как baseline и restore вернёт логирование. НЕ выполнять параллельный MCPconfigure поверх capture.py XML: это FOREIGN_CHANGED и нарушение единственного владельца.

MCP save/configure/get/restore отдельно проверяется DEV как fileAPI; цепочка сама не имеет TTL и не доказывает native1C effect. Полная MCPnativeцепочка требует заранее armed exactbackup/restoreowner, которого эта startupинтеграция не создаёт. Это ограничение сценария, не повод добавлять framework/code в этом кандидате. Parser/TJingest отдельно, actualcapture0.

## Actual infra writer ready (передано пользователем)

Endpoint `onec-logcfg-writer@onec.gbig.internal:22`, forced-SFTP remote `/config`; source10.77.90.2 pinned. Existing external Docker volume **onec-logcfg-writer-secrets** содержит только `/id_ed25519` и `/known_hosts`; MCP readonly mount `/run/mcp-prod-logcfg-writer`, parser его НЕ получает. Infra проверил owncreate/rename/remove из MCPnamespace и nativeROview сcleanup. Данная информация получена от infra/user; runtime owner секреты не читал/не монтировал. Localstartupmount+handlerchecks ещёне выполнены; PROD config_writable=false до ихactualproof.

## Actual RO ТЖ export и разделение manifest

Пользователь подтвердил `/techlog` RO у прежнего `onec-log-reader`; native output/layout содержит fullcluster/IBUUID hierarchy по runtime contract. Это не утверждение actualparseringestion/capture. Parser private manifest: actual ONEC_SOURCES_FILE=`/run/onec-access/sources.conf`, external volume `onec-log-checker-secrets`. MCP использует sanitized `/app/configs/sources.registry.conf`; его НЕЛЬЗЯ использовать вместо parser privateSSHmanifest. Новый writer key остаётся только в отдельном externalMCPvolume `onec-logcfg-writer-secrets`.
