# CloudWire

CloudWire is a macOS client that brings any rclone-supported cloud to the Mac as streamed drives and as truly local, background-synced working copies.

## Language

**Connection** (UI: Verbindung):
A configured account at one cloud provider, backed by one rclone remote.
_Avoid_: Remote (in UI), Account

**Mount** (UI: Laufwerk):
A Connection path permanently attached as a Finder volume whose files are streamed on demand.
_Avoid_: Drive, Volume

**Offline Item** (UI: Offline-Element):
A Selection of one Connection's folders and files, kept as real local files at their cloud path below one Storage Location and synced both ways.
_Avoid_: Pinned file, Cache, Selective sync

**Selection** (UI: Auswahl):
The checked folders and files of an Offline Item. A checked folder includes everything below it, including later additions. Parent folders of checked items are partially selected: what is created locally in them joins the Selection; what appears only in the cloud stays cloud-only. A checked folder or file renamed or moved inside its Offline Item, locally or in the cloud, stays checked under its new name.
_Avoid_: Include list, Filter

**Storage Location** (UI: Speicherort):
The local directory that mirrors an Offline Item's root folder. Renaming or moving it in Finder takes the Offline Item along; if the item's root is a cloud folder, renaming it renames that folder in the cloud.

**Base Folder** (UI: Basisordner):
The default parent directory for new Storage Locations.

**Vault** (UI: Tresor):
A cloud folder whose contents CloudWire encrypts client-side; readable only through CloudWire or rclone.
_Avoid_: Crypt remote, Encrypted drive

**Recovery Key** (UI: Wiederherstellungsschlüssel):
A one-time generated secret that can open a Vault when its password is lost.

**Share** (UI: Freigabe):
A grant of access to a cloud file or folder: Public Link, Internal Link, User/Group Share or Email Share.

**Pause Rule** (UI: Pausenregel):
A condition that suspends Offline Item syncing; Studio Mode pauses while chosen apps run.

**Quiet Period** (UI: Ruhephase):
The time without local changes an Offline Item waits before syncing.

**Change Run** (UI: Änderungslauf):
A sync of an Offline Item because something changed or the user asked for it: local changes, a Cloud Change, a changed Selection, a retry of such a run, or Sync Now. _Avoid_: Priority sync.

**Maintenance Run** (UI: Wartungslauf):
A sync of an Offline Item that only checks: at Core start, after wake, on the hourly safety schedule, or on the periodic check of a cloud without change notifications. Gives way to Change Runs. _Avoid_: Background sync.

**Conflict Copy** (UI: Konfliktkopie):
The cloud version saved beside a file that changed locally and, by someone other than this Offline Item, in the cloud since the last sync.

**Mass-Delete Guard** (UI: Massenlöschschutz):
The stop that requires confirmation when a sync would delete more than half of an Offline Item.

**Free Space Reserve** (UI: Speicherreserve):
The share of a volume's capacity that should stay free after an Offline Item downloads its Selection; CloudWire warns before a Selection would cut into it.

**Core**:
The background service that owns Mounts, syncing, Shares, Vaults and the Activity Log.

**App**:
The user interface client: window, menu bar and Finder extension.

**Activity Log** (UI: Aktivitätsprotokoll):
The persistent record of errors, actions and sync runs.
