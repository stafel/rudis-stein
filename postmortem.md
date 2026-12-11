Die Anforderung aus dem Marketing, Newsletter-E-Mails an die bestehen Kunden versenden zu können,
wurde letzten Freitagabend in Betrieb genommen. Der Entwickler sendet sich selbst einen Newsletter
(gleicher Test wie auf dem Testsystem) um die Funktionalität zu bestätigen. Ein erster Versand wurde
auf Samstag geplant.
Nach Arbeitsbeginn am darauffolgenden Montag werden vermehrt Probleme mit dem E-Mail-Client
durch das Business an den Helpdesk gemeldet. Level 2 hat die meisten der Incidents nach dokumen-
tiertem Lösungsvorgehen abgearbeitet.
Beim CAB-Meeting am Mittwochmorgen wird festgestellt, dass die Spezialthemen-Postfächer keine
neuen E-Mails erhalten haben seit Samstag. Nach einem Neustart des E-Mail-Servers scheint das
Problem für kurze Zeit behoben. Ein nun empfangenes E-Mail an security@rudisautoteile.ch meldet, dass
im Newsletter-Verteiler die E-Mail-Addressen aller Kunden einsehbar sind. Abgesendet wurde das
E-Mail am Montagabend von einem Onlineshop-Kunden.
Das CAB informiert notfallmässig einen Entwickler des Onlineshop-Teams um die Änderung rückgängig
zu machen. Der Entwickler verbindet sich auf das Produktivsystem und setzt einen Datenbankbefehl ab,
welcher seiner Meinung nach die Funktion deaktivieren sollte. Der Onlineshop ist ab diesem Zeitpunkt
nicht mehr erreichbar. Dieser Effekt wird erst nach einer Stunde durch eine Meldung im Helpdesk
bemerkt.
Die Entwickler versuchen zunächst manuell eine ältere Version des Artefakts zu erstellen, dies schlägt
jedoch aufgrund der nicht vorhandenen History und grösseren offenen Entwicklungen fehl. Stabilisierung
der Lage und Wiederherstellung des Onlineshops ist nur durch ein Rückspielen des Backups von
letztem Freitag möglich. Mittlerweile sind über 6 Stunden vergangen zwischen dem Ausfall und der
Wiederherstellung des Onlineshops.
