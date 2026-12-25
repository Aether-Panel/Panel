# Configuración solo con host para Termux

Use el entorno nativo de Android Termux, no un ejecutable genérico de Linux ARM64. Use el almacenamiento privado de Termux, porque el almacenamiento compartido de Android como `/sdcard` no proporciona los permisos de Unix ni los archivos ejecutables que se necesitan aquí. El ejemplo no inicia Docker ni expone la interfaz de administración en la red.

## Compilar y configurar

Compile el frontend desde el **mismo checkout** en un equipo de escritorio usando las versiones de Node y Yarn del proyecto (`cd client && yarn install --frozen-lockfile --ignore-scripts && yarn build`). Antes de compilar Go, copie el directorio `client/frontend/dist` resultante en la misma ruta del checkout del teléfono. Go embebe esos recursos, así que Astro no necesita compilarse en Android.

En Termux, instale las dependencias de compilación con `pkg install git golang clang make`. Compruebe que `go version` cumple la versión de `go.mod`; si no, use una cadena de herramientas de Termux más reciente compatible. SQLite usa CGO, así que compile el panel en Termux con el Clang nativo en lugar de instalar un binario de Linux/ARM64 o desactivar CGO:

```sh
# Desde el checkout del panel, dentro de Termux.
# client/frontend/dist debe contener ya la compilación del frontend correspondiente.
CGO_ENABLED=1 CC=clang go build -o "$HOME/skypanel" ./cmd/panel
mkdir -p "$HOME/.local/share/skypanel"
chmod 700 "$HOME/.local/share/skypanel"
cp -n config.termux.json "$HOME/.local/share/skypanel/config.json"
cd "$HOME/.local/share/skypanel"
"$HOME/skypanel" --config "$PWD/config.json" user add
"$HOME/skypanel" --config "$PWD/config.json" run
```

Cree un administrador al añadir el primer usuario y abra `http://127.0.0.1:8080`. La base de datos SQLite, los registros y los archivos de los servidores quedan relativos al directorio de trabajo privado. Mantenga el mismo directorio de trabajo al reiniciar. Para el arranque automático, use una aplicación Termux:Boot instalada con un script que cambie a ese directorio y ejecute el mismo comando; Android puede terminar igualmente las tareas en segundo plano.

Elija explícitamente el entorno **host** y use una plantilla de confianza que declare soporte de host. Las plantillas solo para Docker no se pueden seleccionar para ejecución directa en el host. `docker.enabled=false` desactiva la inicialización de Docker y excluye Docker de las nuevas definiciones; las definiciones Docker existentes se registran y se dejan sin cambios, nunca se convierten en procesos del host. Si vuelve a Docker, quite esa sobreescritura y use la configuración habitual de Docker. Las actualizaciones del panel basadas en contenedores están desactivadas en este modo; actualice recompilando el binario desde una revisión revisada.

## Límites y seguridad

- El ejemplo desactiva explícitamente la jaula `unshare` del host, que los procesos normales de una aplicación de Android normalmente no pueden crear. Ejecute solo plantillas y binarios de juego de confianza: los procesos corren con el UID de la aplicación de Termux y pueden leer los archivos a los que ese UID tiene acceso. No ofrezca esta configuración como alojamiento multiusuario.
- Android puede restringir las lecturas de procesos y red en `/proc`. La CPU y el RSS pueden mostrarse como cero cuando no están disponibles; la consola, el uso de disco y el informe del ciclo de vida no dependen de esas lecturas.
- Mantenga los puertos de juego por encima de 1024. Elija binarios y dependencias de juego compatibles con Android desde Termux; una plantilla de Linux x86-64 no es un paquete nativo de Android.
- El servidor de archivos sigue comprobando `openat2` al arrancar. Si el dispositivo no puede proporcionarlo, este ejemplo no debilita silenciosamente la política de acceso a archivos. Use un dispositivo compatible en lugar de asumir que todo kernel de Android es compatible.

La compilación cruzada completa para Android/ARM64 y el ciclo de vida en Android no están verificados por CI en este ejemplo. Las comprobaciones del host Linux ejercitan el mismo entorno de ejecución, pero no pueden establecer el comportamiento en segundo plano ni del kernel de Android.
