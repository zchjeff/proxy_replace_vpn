const srv = require('./support/server');

module.exports = async () => {
  await srv.stopServer();
};