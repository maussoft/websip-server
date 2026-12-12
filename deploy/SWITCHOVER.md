# From websip-accounts to the built-in switchboard

This moves an installation that runs websip-server and websip-accounts side by
side to websip-server alone. Everybody keeps their number. Calls in progress
drop, and no telephone can be reached until the last step of the switch, which
is usually under a minute.

Run everything on the server as root, unless it says otherwise.

## Before

Deploy the new binary while the old unit, with `-mint` in it, is still in
place. With that flag it goes on using websip-accounts, so nothing changes yet.

Then look at what is there:

    systemctl cat websip-server websip-accounts
    curl -s http://127.0.0.1:8081/api/stats

- Note the number of `accounts`.
- Compare the websip-server unit with the one in this directory. Flags added on
  the machine have to go into the new unit and into `import-accounts.conf`.
- If websip-accounts runs with `-domain`, give websip-server the same one, in
  both files. An account on another domain cannot log in.
- If websip-accounts gets `STATE_KEY` from its environment there is no
  `state.key` file. Take that line out of `import-accounts.conf`. When
  websip-server has no `STATE_KEY` of its own, write the old key to a file only
  root can read and point the line there instead.

Copy `websip-server.service` and `import-accounts.conf` from this directory to
`/root/switchover/` on the server.

## The switch

Stop websip-server first, so that its telephones sign off, and then
websip-accounts, which writes its file for the last time as it stops.

    systemctl stop websip-server
    systemctl stop websip-accounts

    mkdir -m 0700 /root/switchover/backup
    cp -a /var/lib/private/websip-server /var/lib/private/websip-accounts \
        /etc/systemd/system/websip-server.service /root/switchover/backup/

    install -m 0644 /root/switchover/websip-server.service /etc/systemd/system/
    install -D -m 0644 /root/switchover/import-accounts.conf \
        /etc/systemd/system/websip-server.service.d/import-accounts.conf
    systemctl daemon-reload
    systemctl start websip-server

The backup holds every password with its key. Delete it once you are sure.

## Check

    journalctl -u websip-server -n 30     # "took over the accounts", with a count
    curl -s http://127.0.0.1:8080/api/stats

`accounts` under `switchboard` should be the number noted before, or slightly
more if somebody new has arrived since. `registrations` climbs as telephones
come back. Then call one telephone from another.

If it does not start, the log says why and no account has been changed. Fix it
and start again, or go back.

## Afterwards

    rm /etc/systemd/system/websip-server.service.d/import-accounts.conf
    systemctl daemon-reload
    systemctl restart websip-server       # drops calls, so pick a quiet moment
    systemctl disable websip-accounts

Leave `/var/lib/private/websip-accounts` for a few weeks. Nothing uses it, and
it is the way back.

## Going back

    systemctl stop websip-server
    rm -f /etc/systemd/system/websip-server.service.d/import-accounts.conf
    cp /root/switchover/backup/websip-server.service /etc/systemd/system/
    systemctl daemon-reload
    systemctl enable --now websip-accounts
    systemctl start websip-server

The new binary can stay, since the old unit has `-mint` in it. Do not put back
the old state directory.

Accounts handed out since the switch do not work while you are back on
websip-accounts. They are kept, and work again after switching forward. The
reverse does not hold: the import happens once, so accounts handed out by
websip-accounts after going back are not picked up by a second switch. Do not
stay in between for long.
