# Configuração de Credenciais OAuth 2.0 (Google Cloud)

O **driveway** se comunica diretamente do seu computador com a API oficial do Google Drive — não há nenhum servidor intermediário coletando dados ou segredos. Por isso, você cria o seu próprio arquivo `credentials.json` gratuito no Google Cloud Console (leva cerca de 5 minutos e você faz isso apenas uma vez).

---

## Pré-requisitos

- Uma conta Google (pessoal `@gmail.com` ou Google Workspace).
- Acesso ao [Google Cloud Console](https://console.cloud.google.com/).

> **Custo:** A Google Drive API não cobra taxa de uso para sincronização pessoal dentro das cotas padrão do Google Cloud, e você não precisa cadastrar cartão de crédito para criar um cliente OAuth 2.0.

---

## Passo 1: Criar um projeto no Google Cloud

1. Acesse [https://console.cloud.google.com/](https://console.cloud.google.com/).
2. No topo da página, clique no seletor de projetos (ao lado do logotipo *Google Cloud*) e clique em **Novo projeto (New Project)**.
3. Escolha um nome descritivo, por exemplo `driveway-pessoal`, e clique em **Criar (Create)**.
4. Aguarde alguns segundos e verifique no seletor superior se o novo projeto está selecionado.

---

## Passo 2: Ativar a Google Drive API

1. No menu lateral esquerdo, acesse **APIs e serviços → Biblioteca** (*APIs & Services → Library*).
2. Pesquise por **Google Drive API**.
3. Clique em **Google Drive API** nos resultados e pressione **Ativar (Enable)**.

---

## Passo 3: Configurar a Tela de Permissão OAuth (Google Auth Platform)

> *Nota:* O Google Cloud migrou recentemente parte dessas telas para a seção **Google Auth Platform** (também acessível por **APIs e serviços → Tela de permissão OAuth** / *OAuth consent screen*). Os nomes dos campos são os mesmos.

1. Acesse **Google Auth Platform → Visão geral** (ou **APIs e serviços → Tela de permissão OAuth**).
2. Se aparecer o botão **Primeiros passos (Get started)**, clique nele:
   - **Nome do app (App name):** `driveway`
   - **E-mail de suporte do usuário (User support email):** selecione o seu e-mail.
   - **Público-alvo (Audience):** escolha **Externo (External)** para contas Gmail pessoais (ou *Interno* se você usar uma conta Google Workspace da sua própria organização).
   - **Informações de contato do desenvolvedor:** informe o seu e-mail.
   - Aceite a política de dados e clique em **Criar / Salvar e continuar**.
3. *(Opcional, se exibido no assistente clássico)* Em **Escopos (Scopes)**, o `driveway` solicita durante o login:
   - `https://www.googleapis.com/auth/drive` (leitura e escrita de arquivos no seu Google Drive)
   - `https://www.googleapis.com/auth/userinfo.email` (exibir qual conta está conectada)
4. Em **Público-alvo (Audience) → Usuários de teste (Test users)**, clique em **Adicionar usuários (Add users)** e informe o **seu próprio e-mail do Google**.

---

## Atenção: Modo "Em teste" (Testing) vs "Em produção" (In Production)

Este é o detalhe mais importante de toda a configuração OAuth do Google:

| Modo do aplicativo | Validade do login (Refresh Token) | Quem pode usar | Tela de aviso no login |
| :--- | :--- | :--- | :--- |
| **Em teste (*Testing*)** | **Expira a cada 7 dias** (exige novo login toda semana) | Somente e-mails em *Test users* | Aviso simples de app em teste |
| **Em produção (*In Production*)** *(Recomendado)* | **Não expira em 7 dias** (permanente enquanto em uso) | Sua conta (até 100 usuários sem verificação) | Aviso único *"O Google não verificou este app"* |

### Por que recomendamos "Em produção" para uso pessoal?

Por padrão, todo aplicativo OAuth externo criado no Google Cloud começa no status **Em teste (*Testing*)**. Nesse modo, o Google revoga automaticamente os *refresh tokens* após **7 dias**, o que faria o `driveway` pedir autenticação novamente toda semana.

Para evitar essa expiração semanal:

1. Vá em **Google Auth Platform → Público-alvo (Audience)** (ou **APIs e serviços → Tela de permissão OAuth**).
2. Na seção **Status de publicação (Publishing status)**, clique em **Publicar aplicativo (Publish App)** e confirme.
3. **Você NÃO precisa enviar o app para verificação do Google!** Apps em produção sem verificação funcionam normalmente para uso pessoal (com limite de até 100 usuários).
4. Na primeira vez que você fizer login no `driveway`, o Google exibirá uma única vez a tela **"O Google não verificou este app"** (*Google hasn't verified this app*):
   - Clique em **Avançado (Advanced)**;
   - Clique em **Acessar driveway (não seguro)** (*Go to driveway (unsafe)*);
   - Clique em **Continuar (Continue)** e marque a permissão de acesso ao Google Drive.

Como foi **você mesmo** quem criou o projeto no Google Cloud e o arquivo `credentials.json` fica exclusivamente na sua máquina, autorizar o próprio aplicativo é totalmente seguro.

> Se preferir manter o aplicativo em **Em teste (*Testing*)**, tudo funcionará igualmente — apenas lembre-se de que será necessário repetir o login a cada 7 dias quando o token expirar.

---

## Passo 4: Criar o ID do Cliente OAuth 2.0 (Aplicativo para computador)

1. No menu lateral, acesse **Google Auth Platform → Clientes (Clients)** (ou **APIs e serviços → Credenciais** / *Credentials*).
2. Clique em **+ Criar credenciais → ID do cliente OAuth** (*Create Credentials → OAuth client ID*).
3. Em **Tipo de aplicativo (Application type)**, selecione **Aplicativo para computador (Desktop app)**.
4. Dê um nome ao cliente (por exemplo `driveway Linux`) e clique em **Criar (Create)**.
5. Na janela de confirmação, clique em **Fazer download do JSON (Download JSON)**.

O navegador baixará um arquivo com nome parecido com `client_secret_123456-xxxx.apps.googleusercontent.com.json`.

> **Não compartilhe esse arquivo.** Ele identifica o seu cliente OAuth pessoal no Google Cloud.

---

## Passo 5: Instalar o `credentials.json` e fazer login

Você pode fornecer o arquivo baixado de duas formas:

### Opção A — Copiando diretamente para o diretório de configuração

```bash
mkdir -p ~/.config/driveway
cp ~/Downloads/client_secret_*.json ~/.config/driveway/credentials.json
chmod 600 ~/.config/driveway/credentials.json
```

Depois, inicie a autenticação pela linha de comando:

```bash
driveway auth login
```

### Opção B — Passando o caminho ou usando a interface web

Pela CLI:

```bash
driveway auth login --credentials ~/Downloads/client_secret_*.json
```

Ou pela interface web local:

```bash
driveway ui
```

Na interface web, abra a aba de autenticação/configuração, importe ou informe o caminho do `credentials.json` e clique para conectar com sua conta Google.

### O que acontece durante o login?

1. O `driveway` abre um servidor HTTP temporário em loopback (`http://127.0.0.1:<porta>/callback`) usando OAuth 2.0 com **PKCE**.
2. O navegador padrão é aberto na tela de login do Google (a URL também é exibida no terminal caso queira copiar manualmente).
3. Após autorizar o acesso, o token é salvo localmente em `~/.config/driveway/token.json` com permissão `0600` (legível apenas pelo seu usuário).

Verifique se tudo deu certo:

```bash
driveway auth status
driveway status
```

---

## Resolução de problemas comuns

### Erro `403: access_denied` ("Acesso bloqueado: o app não concluiu o processo de verificação")

- O aplicativo ainda está no modo **Em teste (Testing)** e o e-mail usado no login não está listado em **Usuários de teste (Test users)**.
- **Solução:** adicione seu e-mail em *Test users* ou clique em **Publicar aplicativo (Publish App)** conforme explicado na seção [Modo "Em teste" vs "Em produção"](#atenção-modo-em-teste-testing-vs-em-produção-in-production).

### Erro `invalid_grant` / token expirando após 7 dias

- Sintoma clássico de um projeto deixado em modo **Em teste (Testing)**.
- **Solução:** mude o status de publicação para **Em produção (In Production)** no Google Cloud Console e execute `driveway auth login` novamente.

### Navegador não abriu automaticamente

- Copie o link `https://accounts.google.com/...` exibido no terminal e abra manualmente no seu navegador na mesma máquina (o redirecionamento para `127.0.0.1` completará o login automaticamente).
