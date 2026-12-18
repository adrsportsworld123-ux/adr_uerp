ADR ERP - installation package
================================

Installs the whole system on ONE Windows PC (Windows 10/11 or Server 2016+,
64-bit): the server (API + database), the back office (web admin) and a
till (ADR POS).


INSTALL
-------
1. Copy this folder to the PC (or unzip it).
2. Double-click Install.cmd and allow Administrator access.
3. Answer the questions (Enter accepts the value in [brackets]):
     - PostgreSQL: the one already on the PC (its superuser password), or
       let the installer install PostgreSQL 16 (needs internet, unless the
       package has a prereqs\ folder).
     - a NEW database name - an existing database is never changed
     - your business, the owner's sign-in, the platform admin
     - ports (8080 API, 3000 web admin by default), and whether other PCs
       or tills on your network will connect
     - the subscription plan (and its free trial)
4. At the end the back office opens. Sign in with the merchant code, the
   owner's email and password. "ADR ERP Admin" and "ADR POS" are on the
   desktop.

If anything fails, the installer undoes what it did (the new database too)
and keeps the log in <install folder>\logs\install.log.

Unattended (many shops, same steps):
    Install.cmd -AnswerFile answers.json
  Start from answers.sample.json. It holds passwords: delete it afterwards.


AFTER INSTALLING
----------------
- Pair the till: back office > Organization > POS Terminals > add a till >
  "Pair", then enter the code in ADR POS.
- Other tills on the network (if you said yes to network access): their
  server address is http://<this PC's name>:8080
- The API and web admin run in the background as Windows tasks
  ("ADR ERP API", "ADR ERP Web") that start with Windows and restart
  themselves if they stop. Logs: <install folder>\logs
- Settings: <install folder>\config\erp.env (only Administrators can read
  it). What was installed: config\install.json and INSTALLED.txt.
- BACK UP THE DATABASE regularly (pg_dump), e.g. with a Windows scheduled
  task. The installer doesn't schedule backups.


UNINSTALL
---------
Start menu > ADR ERP > Uninstall ADR ERP (or Apps & features > ADR ERP).
The database is KEPT unless you choose to delete it; if you do, a backup
is written first to Public Documents\ADR ERP backups. PostgreSQL itself is
never removed.

Unattended:  Uninstall.cmd -Yes                 (keeps the database)
             set ERP_PG_PASSWORD=...  then
             Uninstall.cmd -Yes -DeleteDatabase (backs up, then deletes)


BUILDING THIS PACKAGE (developers)
----------------------------------
    powershell -ExecutionPolicy Bypass -File installer\build-package.ps1 [-Zip] [-IncludePostgres] [-SkipPos]
Output: dist\ADR-ERP-<version>\ (and .zip). Needs Go, Node.js 20.9+,
Flutter (unless -SkipPos) and a local PostgreSQL (for psql/pg_dump).
