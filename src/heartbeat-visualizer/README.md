# Heartbeat Visualizer

This project was bootstrapped with [Create React App](https://github.com/facebook/create-react-app).

## Visualization Library

**This project now uses [Recharts](https://recharts.org/) for all charting and heartbeat animation. Chart.js is no longer used or required.**

## Available Scripts

In the project directory, you can run:

### `npm start`

Runs the app in development mode.  
Open [http://localhost:3000](http://localhost:3000) to view it in your browser.

The page will reload when you make changes.  
You may also see any lint errors in the console.

### `npm test`

Launches the test runner in the interactive watch mode.  
See the section about [running tests](https://facebook.github.io/create-react-app/docs/running-tests) for more information.

### `npm run build`

Builds the app for production to the `build` folder.  
It correctly bundles React in production mode and optimizes the build for the best performance.

The build is minified and the filenames include the hashes.  
Your app is ready to be deployed!

See the section about [deployment](https://facebook.github.io/create-react-app/docs/deployment) for more information.

### `npm run eject`

**Note: this is a one-way operation. Once you `eject`, you can't go back!**

If you aren't satisfied with the build tool and configuration choices, you can `eject` at any time. This command will remove the single build dependency from your project.

Instead, it will copy all the configuration files and the transitive dependencies (webpack, Babel, ESLint, etc) right into your project so you have full control over them. All of the commands except `eject` will still work, but they will point to the copied scripts so you can tweak them. At this point you're on your own.

You don't have to ever use `eject`. The curated feature set is suitable for small and middle deployments, and you shouldn't feel obligated to use this feature. However we understand that this tool wouldn't be useful if you couldn't customize it when you are ready for it.

## Learn More

You can learn more in the [Create React App documentation](https://facebook.github.io/create-react-app/docs/getting-started).

To learn React, check out the [React documentation](https://reactjs.org/).

## Heartbeat Animation

- Heartbeat data is animated using React state and Recharts.
- The chart will only advance to the next dataset after all lines are fully rendered.

## Authentication

The Earthworm server requires a bearer token with the `read` role (see `docs/security.md`). Enter it in the "Read token" field in the
header and choose "Save token". The token is stored in `sessionStorage` only (cleared when the tab closes or when you choose "Log out"),
is sent as an `Authorization: Bearer` header for REST calls and as a `bearer.<token>` WebSocket subprotocol, and is never put in a URL or
logged. The token is only sent to the configured cluster hosts. On a REST 401/403, or after 3 consecutive WebSocket connections that fail before opening (browsers cannot tell a rejected token from a server that is down), the dashboard shows a message, stops reconnecting and prompts for a token again. Saving a token, even the same one, reconnects. When the server runs with
`EARTHWORM_AUTH=disabled` on loopback, no token is needed.

## Troubleshooting

If you encounter issues with chart rendering, ensure you have removed all Chart.js code and dependencies, and that Recharts is installed:

```sh
npm install recharts
